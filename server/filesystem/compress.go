package filesystem

import (
	"context"
	"fmt"
	"io"
	iofs "io/fs"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"emperror.dev/errors"
	"github.com/klauspost/compress/zip"
	"github.com/mholt/archives"

	"github.com/pterodactyl/wings/internal/ufs"
	"github.com/pterodactyl/wings/server/filesystem/archiverext"
)

// CompressFiles compresses all the files matching the given paths in the
// specified directory. This function also supports passing nested paths to only
// compress certain files and folders when working in a larger directory. This
// effectively creates a local backup, but rather than ignoring specific files
// and folders, it takes an allow-list of files and folders.
//
// All paths are relative to the dir that is passed in as the first argument,
// and the compressed file will be placed at that location named
// `archive-{date}.tar.gz`.
func (fs *Filesystem) CompressFiles(dir string, paths []string) (ufs.FileInfo, error) {
	a := &Archive{Filesystem: fs, BaseDirectory: dir, Files: paths}
	d := path.Join(
		dir,
		fmt.Sprintf("archive-%s.tar.gz", strings.ReplaceAll(time.Now().Format(time.RFC3339), ":", "")),
	)
	f, err := fs.unixFS.OpenFile(d, ufs.O_WRONLY|ufs.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cw := ufs.NewCountedWriter(f)
	if err := a.Stream(context.Background(), cw); err != nil {
		return nil, err
	}
	if cw.BytesWritten() < 0 || !fs.unixFS.CanFit(cw.BytesWritten()) {
		_ = fs.unixFS.Remove(d)
		return nil, newFilesystemError(ErrCodeDiskSpace, nil)
	}
	fs.unixFS.Add(cw.BytesWritten())
	return f.Stat()
}

func (fs *Filesystem) archiverFileSystem(ctx context.Context, p string) (iofs.FS, io.Closer, error) {
	f, err := fs.unixFS.Open(p)
	if err != nil {
		return nil, nil, err
	}
	// Do not use defer to close `f`, it will likely be used later.

	format, _, err := archives.Identify(ctx, filepath.Base(p), f)
	if err != nil && !errors.Is(err, archives.NoMatch) {
		_ = f.Close()
		return nil, nil, err
	}

	// Reset the file reader.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, nil, err
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}

	if format != nil {
		switch ff := format.(type) {
		case archives.Zip:
			// zip.Reader is more performant than ArchiveFS, because zip.Reader caches content information
			// and zip.Reader can open several content files concurrently because of io.ReaderAt requirement
			// while ArchiveFS can't.
			// zip.Reader doesn't suffer from issue #330 and #310 according to local test (but they should be fixed anyway)
			reader, err := zip.NewReader(f, info.Size())
			if err != nil {
				_ = f.Close()
				return nil, nil, err
			}
			return reader, f, nil
		case archives.Extraction:
			return &archives.ArchiveFS{Stream: io.NewSectionReader(f, 0, info.Size()), Format: ff, Context: ctx}, f, nil
		case archives.Compression:
			return archiverext.FileFS{File: f, Compression: ff}, f, nil
		}
	}
	_ = f.Close()
	return nil, nil, archives.NoMatch
}

// SpaceAvailableForDecompression looks through a given archive and determines
// if decompressing it would put the server over its allocated disk space limit.
func (fs *Filesystem) SpaceAvailableForDecompression(ctx context.Context, dir string, file string) error {
	// 7z performs the authoritative archive inspection for encrypted and newer
	// formats in DecompressFile. Its listing is not exposed as an io/fs tree, so
	// avoid treating an encrypted archive as a generic inspection failure here.
	if _, err := exec.LookPath("7z"); err == nil {
		return nil
	}
	if _, err := exec.LookPath("7zz"); err == nil {
		return nil
	}
	// Don't waste time trying to determine this if we know the server will have the space for
	// it since there is no limit.
	if fs.MaxDisk() <= 0 {
		return nil
	}

	fsys, archive, err := fs.archiverFileSystem(ctx, filepath.Join(dir, file))
	if err != nil {
		if errors.Is(err, archives.NoMatch) {
			return newFilesystemError(ErrCodeUnknownArchive, err)
		}
		return err
	}
	defer archive.Close()

	var size atomic.Int64
	return iofs.WalkDir(fsys, ".", func(path string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			// Stop walking if the context is canceled.
			return ctx.Err()
		default:
			info, err := d.Info()
			if err != nil {
				return err
			}
			fileSize := info.Size()
			if fileSize <= 0 {
				return nil
			}
			current := size.Load()
			if fileSize > math.MaxInt64-current {
				return newFilesystemError(ErrCodeDiskSpace, nil)
			}
			next := current + fileSize
			if !fs.unixFS.CanFit(next) {
				return newFilesystemError(ErrCodeDiskSpace, nil)
			}
			size.Store(next)
			return nil
		}
	})
}

// DecompressFile will decompress a file in a given directory by using the
// archiver tool to infer the file type and go from there. This will walk over
// all the files within the given archive and ensure that there is not a
// zip-slip attack being attempted by validating that the final path is within
// the server data directory.
func (fs *Filesystem) DecompressFile(ctx context.Context, dir string, file string, password ...string) error {
	if err := fs.decompressWith7z(ctx, dir, file, password...); err == nil {
		return nil
	} else if !errors.Is(err, errSevenZipUnavailable) {
		return err
	}

	f, err := fs.unixFS.Open(filepath.Join(dir, file))
	if err != nil {
		return err
	}
	defer f.Close()

	// Identify the type of archive we are dealing with.
	format, input, err := archives.Identify(ctx, filepath.Base(file), f)
	if err != nil {
		if errors.Is(err, archives.NoMatch) {
			return newFilesystemError(ErrCodeUnknownArchive, err)
		}
		return err
	}

	return fs.extractStream(ctx, extractStreamOptions{
		FileName:  file,
		Directory: dir,
		Format:    format,
		Reader:    input,
	})
}

var errSevenZipUnavailable = errors.New("7z is not available")

// decompressWith7z handles encrypted archives and formats unsupported by the Go
// archiver. If 7z is unavailable, the caller falls back to the existing implementation.
func (fs *Filesystem) decompressWith7z(ctx context.Context, dir, file string, password ...string) error {
	tool, err := exec.LookPath("7z")
	if err != nil {
		tool, err = exec.LookPath("7zz")
	}
	if err != nil {
		return errSevenZipUnavailable
	}

	archive := filepath.Join(fs.Path(), dir, file)
	output, err := exec.CommandContext(ctx, tool, "t", "-bso0", "-bse1", "-p-", archive).CombinedOutput()
	if err != nil && len(password) == 0 && looksLikePasswordError(string(output)) {
		return newFilesystemError(ErrCodePasswordRequired, nil)
	}
	if len(password) == 0 {
		return errSevenZipUnavailable
	}

	// Listing an encrypted archive does not verify the password: 7z can read
	// the file names while still accepting an incorrect password. Test the
	// password before extracting so a failed attempt cannot create/truncate
	// zero-byte files in the server directory.
	output, err = exec.CommandContext(ctx, tool, "t", "-bso0", "-bse1", "-p"+password[0], archive).CombinedOutput()
	if err != nil {
		if looksLikePasswordError(string(output)) {
			return newFilesystemError(ErrCodeInvalidPassword, nil)
		}
		return fmt.Errorf("7z test failed")
	}

	if err := validateSevenZipEntries(ctx, tool, archive, password[0]); err != nil {
		return err
	}

	destination := filepath.Join(fs.Path(), dir)
	// The archive has already passed password and path validation above. Extract
	// directly into the requested directory so the resulting files remain
	// visible to the daemon's directory listing and are not removed together
	// with a temporary staging directory after the request completes.
	args := []string{"x", "-y", "-bso0", "-bse1", "-p" + password[0], "-o" + destination, archive}
	output, err = exec.CommandContext(ctx, tool, args...).CombinedOutput()
	if err != nil {
		if looksLikePasswordError(string(output)) {
			return newFilesystemError(ErrCodeInvalidPassword, nil)
		}
		return fmt.Errorf("7z extraction failed: %s", strings.TrimSpace(string(output)))
	}

	entries, err := os.ReadDir(destination)
	if err != nil || len(entries) == 0 {
		return fmt.Errorf("7z extraction produced no files")
	}

	return nil
}

func validateSevenZipEntries(ctx context.Context, tool, archive, password string) error {
	output, err := exec.CommandContext(ctx, tool, "l", "-slt", "-p"+password, archive).CombinedOutput()
	if err != nil {
		if looksLikePasswordError(string(output)) {
			return newFilesystemError(ErrCodeInvalidPassword, nil)
		}
		return fmt.Errorf("unable to inspect archive")
	}

	for _, line := range strings.Split(string(output), "\n") {
		if !strings.HasPrefix(line, "Path = ") {
			continue
		}
		name := strings.TrimPrefix(line, "Path = ")
		if name == "" {
			continue
		}
		if filepath.Clean(name) == filepath.Clean(archive) {
			continue
		}
		clean := filepath.Clean(filepath.FromSlash(name))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return newFilesystemError(ErrCodePathResolution, nil)
		}
	}

	return nil
}

func looksLikePasswordError(output string) bool {
	output = strings.ToLower(output)
	return strings.Contains(output, "wrong password") || strings.Contains(output, "can not open encrypted") || strings.Contains(output, "enter password") || strings.Contains(output, "encrypted")
}

// ExtractStreamUnsafe .
func (fs *Filesystem) ExtractStreamUnsafe(ctx context.Context, dir string, r io.Reader) error {
	format, input, err := archives.Identify(ctx, "archive.tar.gz", r)
	if err != nil {
		if errors.Is(err, archives.NoMatch) {
			return newFilesystemError(ErrCodeUnknownArchive, err)
		}
		return err
	}
	return fs.extractStream(ctx, extractStreamOptions{
		Directory: dir,
		Format:    format,
		Reader:    input,
	})
}

type extractStreamOptions struct {
	// The directory to extract the archive to.
	Directory string
	// File name of the archive.
	FileName string
	// Format of the archive.
	Format archives.Format
	// Reader for the archive.
	Reader io.Reader
}

func (fs *Filesystem) extractStream(ctx context.Context, opts extractStreamOptions) error {
	// See if it's a compressed archive, such as TAR or a ZIP
	ex, ok := opts.Format.(archives.Extractor)
	if !ok {
		// If not, check if it's a single-file compression, such as
		// .log.gz, .sql.gz, and so on
		de, ok := opts.Format.(archives.Decompressor)
		if !ok {
			return nil
		}

		// Strip the compression suffix
		p := filepath.Join(opts.Directory, strings.TrimSuffix(opts.FileName, opts.Format.Extension()))

		// Make sure it's not ignored
		if err := fs.IsIgnored(p); err != nil {
			return nil
		}

		reader, err := de.OpenReader(opts.Reader)
		if err != nil {
			return err
		}
		defer reader.Close()

		// Open the file for creation/writing
		f, err := fs.unixFS.OpenFile(p, ufs.O_WRONLY|ufs.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()

		// Read in 4 KB chunks
		buf := make([]byte, 4096)
		for {
			n, err := reader.Read(buf)
			if n > 0 {

				// Check quota before writing the chunk
				if quotaErr := fs.HasSpaceFor(int64(n)); quotaErr != nil {
					return quotaErr
				}

				// Write the chunk
				if _, writeErr := f.Write(buf[:n]); writeErr != nil {
					return writeErr
				}

				// Add to quota
				fs.addDisk(int64(n))
			}

			if err != nil {
				// EOF are expected
				if err == io.EOF {
					break
				}

				// Return any other
				return err
			}
		}

		return nil
	}

	// Decompress and extract archive
	return ex.Extract(ctx, opts.Reader, func(ctx context.Context, f archives.FileInfo) error {
		p := filepath.Join(opts.Directory, f.NameInArchive)
		// If it is ignored, just don't do anything with the entry and skip over it.
		if err := fs.IsIgnored(p); err != nil {
			return nil
		}
		// Create directories explicitly; an empty one has no file to create it
		// implicitly and would otherwise be dropped during extraction.
		if f.IsDir() {
			if err := fs.mkdirAll(p, 0o755); err != nil {
				return wrapError(err, opts.FileName)
			}
			return nil
		}
		r, err := f.Open()
		if err != nil {
			return err
		}
		defer r.Close()
		if err := fs.Write(p, r, f.Size(), f.Mode()); err != nil {
			return wrapError(err, opts.FileName)
		}
		// Update the file modification time to the one set in the archive.
		if err := fs.Chtimes(p, f.ModTime(), f.ModTime()); err != nil {
			return wrapError(err, opts.FileName)
		}
		return nil
	})
}
