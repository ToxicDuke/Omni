package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/pterodactyl/wings/internal/ufs"
	"github.com/pterodactyl/wings/server/filesystem"
	ignorematcher "github.com/sabhiram/go-gitignore"
)

// V2ChunkSize is deliberately fixed. Stable chunk boundaries let two backups
// reuse unchanged file ranges without depending on compression stream offsets.
const V2ChunkSize = 8 * 1024 * 1024

// V2Manifest is an immutable description of a server filesystem backup. Files
// refer to content-addressed chunks; the Panel stores those chunks per server.
type V2Manifest struct {
	Version int      `json:"version"`
	Files   []V2File `json:"files"`
}

// V2File preserves the metadata required to reconstruct a standard tar archive.
type V2File struct {
	Path     string      `json:"path"`
	Type     string      `json:"type"`
	Mode     fs.FileMode `json:"mode"`
	Size     int64     `json:"size"`
	ModTime  time.Time `json:"mtime"`
	UID      int       `json:"uid,omitempty"`
	GID      int       `json:"gid,omitempty"`
	Linkname string    `json:"linkname,omitempty"`
	Chunks   []V2Chunk `json:"chunks,omitempty"`
}

// V2Chunk identifies one fixed-size plaintext range by SHA-256.
type V2Chunk struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// BuildV2Manifest walks fs in lexical order and hashes regular-file content.
// It does not upload chunks; the caller can stream the same file ranges to the
// Panel after chunks/plan identifies which hashes are missing.
func BuildV2Manifest(ctx context.Context, serverFS *filesystem.Filesystem, ignoreRules ...string) (V2Manifest, error) {
	manifest := V2Manifest{Version: 2}
	var files []V2File
	var ignored *ignorematcher.GitIgnore
	if len(ignoreRules) > 0 && ignoreRules[0] != "" {
		ignored = ignorematcher.CompileIgnoreLines(strings.Split(ignoreRules[0], "\n")...)
	}
	err := ufs.WalkDir(serverFS.UnixFS(), ".", func(name string, entry ufs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		entryPath := path.Clean(name)
		if entryPath != "." && ignored != nil && ignored.MatchesPath(entryPath) {
			return nil
		}
		fileEntry := V2File{Path: entryPath, Mode: info.Mode(), Size: info.Size(), ModTime: info.ModTime()}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok { fileEntry.UID, fileEntry.GID = int(stat.Uid), int(stat.Gid) }
		if info.IsDir() { fileEntry.Type = "directory"; fileEntry.Size = 0; files = append(files, fileEntry); return nil }
		if info.Mode()&fs.ModeSymlink != 0 {
			fileEntry.Type = "symlink"; fileEntry.Size = 0
			link, err := os.Readlink(filepath.Join(serverFS.Path(), entryPath)); if err != nil { return err }; fileEntry.Linkname = link
			files = append(files, fileEntry); return nil
		}
		if !info.Mode().IsRegular() { return nil }
		fileEntry.Type = "file"
		file, _, err := serverFS.File(name)
		if err != nil {
			return err
		}
		chunks, err := hashV2Chunks(file)
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		fileEntry.Chunks = chunks; files = append(files, fileEntry)
		return nil
	})
	if err != nil {
		return V2Manifest{}, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	manifest.Files = files
	return manifest, nil
}

func hashV2Chunks(r io.Reader) ([]V2Chunk, error) {
	buf := make([]byte, V2ChunkSize)
	var chunks []V2Chunk
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			sum := sha256.Sum256(buf[:n])
			chunks = append(chunks, V2Chunk{SHA256: hex.EncodeToString(sum[:]), Size: int64(n)})
		}
		if err == io.EOF {
			return chunks, nil
		}
		if err == io.ErrUnexpectedEOF {
			return chunks, nil
		}
		if err != nil {
			return nil, err
		}
	}
}
