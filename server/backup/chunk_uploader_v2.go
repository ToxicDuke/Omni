package backup

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/server/filesystem"
)

// UploadMissingV2Chunks uploads only chunks returned by Panel's plan endpoint.
// Chunk offsets are derived from the immutable file order in the manifest, so
// already-present content is neither reread nor transmitted.
func UploadMissingV2Chunks(ctx context.Context, serverFS *filesystem.Filesystem, manifest V2Manifest, uploads []remote.BackupChunkUpload) error {
	locations := make(map[string]v2ChunkLocation)
	for _, file := range manifest.Files {
		var offset int64
		for _, chunk := range file.Chunks {
			locations[chunk.SHA256] = v2ChunkLocation{path: file.Path, offset: offset, size: chunk.Size}
			offset += chunk.Size
		}
	}
	client := newS3HTTPClient(30 * time.Minute)
	for _, upload := range uploads {
		location, ok := locations[upload.SHA256]
		if !ok {
			return fmt.Errorf("backup v2: Panel requested chunk %s absent from manifest", upload.SHA256)
		}
		if err := uploadV2Chunk(ctx, client, filepath.Join(serverFS.Path(), location.path), location, upload.URL); err != nil {
			return err
		}
	}
	return nil
}

// GenerateV2RemoteBackup executes the complete v2 upload handshake. It is
// intentionally separate from S3Backup.Generate until v2 restore and download
// are available; a node must never publish a backup it cannot restore.
func GenerateV2RemoteBackup(ctx context.Context, client remote.Client, backupID string, serverFS *filesystem.Filesystem, ignore ...string) (V2Manifest, error) {
	manifest, err := BuildV2Manifest(ctx, serverFS, ignore...)
	if err != nil {
		return V2Manifest{}, fmt.Errorf("backup v2: build manifest: %w", err)
	}
	plan, err := client.PlanBackupChunks(ctx, backupID, v2PlanChunks(manifest))
	if err != nil {
		return V2Manifest{}, fmt.Errorf("backup v2: plan chunks: %w", err)
	}
	if plan.Format != "v2" {
		return V2Manifest{}, fmt.Errorf("backup v2: Panel returned unsupported format %q", plan.Format)
	}
	if err := UploadMissingV2Chunks(ctx, serverFS, manifest, plan.Uploads); err != nil {
		return V2Manifest{}, fmt.Errorf("backup v2: upload missing chunks: %w", err)
	}
	if err := client.CommitBackupChunks(ctx, backupID, v2RemoteManifest(manifest)); err != nil {
		return V2Manifest{}, fmt.Errorf("backup v2: commit manifest: %w", err)
	}
	return manifest, nil
}

// v2PlanChunks removes duplicate hashes: Panel only needs one existence check
// and one upload URL for identical file ranges within the same server backup.
func v2PlanChunks(manifest V2Manifest) []remote.BackupChunk {
	chunks := make([]remote.BackupChunk, 0)
	seen := make(map[string]struct{})
	for _, file := range manifest.Files {
		for _, chunk := range file.Chunks {
			if _, ok := seen[chunk.SHA256]; ok { continue }
			seen[chunk.SHA256] = struct{}{}
			chunks = append(chunks, remote.BackupChunk{SHA256: chunk.SHA256, Size: chunk.Size})
		}
	}
	return chunks
}

func v2RemoteManifest(manifest V2Manifest) remote.BackupManifest {
	out := remote.BackupManifest{Version: manifest.Version, Files: make([]remote.BackupManifestFile, 0, len(manifest.Files))}
	for _, file := range manifest.Files {
		entry := remote.BackupManifestFile{Path: file.Path, Type: file.Type, Mode: uint32(file.Mode), Size: file.Size, ModTime: file.ModTime.UTC().Format(time.RFC3339Nano), UID: file.UID, GID: file.GID, Linkname: file.Linkname, Chunks: make([]remote.BackupChunk, len(file.Chunks))}
		for i, chunk := range file.Chunks { entry.Chunks[i] = remote.BackupChunk{SHA256: chunk.SHA256, Size: chunk.Size} }
		out.Files = append(out.Files, entry)
	}
	return out
}

type v2ChunkLocation struct { path string; offset, size int64 }

func uploadV2Chunk(ctx context.Context, client *http.Client, path string, chunk v2ChunkLocation, url string) error {
	f, err := os.Open(path)
	if err != nil { return err }
	defer f.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, io.NewSectionReader(f, chunk.offset, chunk.size))
	if err != nil { return err }
	req.ContentLength = chunk.size
	res, err := client.Do(req)
	if err != nil { return err }
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 { return fmt.Errorf("backup v2: upload chunk %s: %s", chunk.path, res.Status) }
	return nil
}
