package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/pterodactyl/wings/remote"
)

// AssembleV2Archive returns a streaming tar.gz reconstructed from a v2 manifest.
// The caller can pass the returned reader directly to the existing Restore method.
func AssembleV2Archive(ctx context.Context, response remote.BackupManifestResponse) io.ReadCloser {
	reader, writer := io.Pipe()
	go func() {
		gz := gzip.NewWriter(writer); tarWriter := tar.NewWriter(gz)
		err := writeV2Tar(ctx, tarWriter, response)
		if closeErr := tarWriter.Close(); err == nil { err = closeErr }
		if closeErr := gz.Close(); err == nil { err = closeErr }
		_ = writer.CloseWithError(err)
	}()
	return reader
}

func writeV2Tar(ctx context.Context, tw *tar.Writer, response remote.BackupManifestResponse) error {
	if response.Format != "v2" { return fmt.Errorf("backup v2: unexpected manifest format %q", response.Format) }
	urls := make(map[string]remote.BackupManifestDownloadChunk, len(response.Chunks))
	for _, chunk := range response.Chunks { urls[chunk.SHA256] = chunk }
	client := &http.Client{Timeout: time.Hour}
	for _, file := range response.Manifest.Files {
		header := &tar.Header{Name: file.Path, Mode: int64(file.Mode), Size: file.Size, ModTime: parseV2Time(file.ModTime), Uid: file.UID, Gid: file.GID, Linkname: file.Linkname}
		switch file.Type { case "directory": header.Typeflag = tar.TypeDir; header.Size = 0; case "symlink": header.Typeflag = tar.TypeSymlink; header.Size = 0; default: header.Typeflag = tar.TypeReg }
		if err := tw.WriteHeader(header); err != nil { return err }
		for _, reference := range file.Chunks {
			chunk, ok := urls[reference.SHA256]; if !ok { return fmt.Errorf("backup v2: missing URL for chunk %s", reference.SHA256) }
			if err := copyVerifiedV2Chunk(ctx, client, tw, chunk, reference); err != nil { return err }
		}
	}
	return nil
}

func copyVerifiedV2Chunk(ctx context.Context, client *http.Client, dst io.Writer, source remote.BackupManifestDownloadChunk, reference remote.BackupChunk) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, source.URL, nil); if err != nil { return err }
	response, err := client.Do(request); if err != nil { return err }; defer response.Body.Close()
	if response.StatusCode != http.StatusOK { return fmt.Errorf("backup v2: download chunk %s: %s", reference.SHA256, response.Status) }
	hash := sha256.New(); written, err := io.CopyN(io.MultiWriter(dst, hash), response.Body, reference.Size)
	if err != nil || written != reference.Size { return fmt.Errorf("backup v2: read chunk %s: %w", reference.SHA256, err) }
	if fmt.Sprintf("%x", hash.Sum(nil)) != reference.SHA256 { return fmt.Errorf("backup v2: checksum mismatch for chunk %s", reference.SHA256) }
	return nil
}

func parseV2Time(value string) time.Time { parsed, _ := time.Parse(time.RFC3339Nano, value); return parsed }
