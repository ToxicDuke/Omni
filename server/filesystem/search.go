package filesystem

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gabriel-vasile/mimetype"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/pterodactyl/wings/internal/ufs"
)

const (
	searchPageSize       = 200
	searchTimeLimit      = 2 * time.Second
	searchCursorLifetime = 2 * time.Minute
	maxSearchCursors     = 24
	maxSearchQueueBytes  = 2 << 20
	searchWindow         = 4000
)

var (
	ErrSearchInvalid   = errors.New("invalid search directory or query")
	ErrSearchDirectory = errors.New("search directory not found")
	ErrSearchExpired   = errors.New("file search has expired or changed")
	ErrSearchBusy      = errors.New("too many concurrent file searches")

	searchSlots   = make(chan struct{}, 4)
	searchMu      sync.Mutex
	searchCursors = make(map[string]*fileSearch)
)

type SearchRequest struct {
	Directory string `json:"directory"`
	Query     string `json:"query"`
	Cursor    string `json:"cursor"`
}

type SearchPage struct {
	Files      []Stat  `json:"files"`
	Cursor     *string `json:"cursor"`
	Incomplete bool    `json:"incomplete"`
}

type fileSearch struct {
	fs          *Filesystem
	root, query string
	byPath      bool
	queue       []string
	queueBytes  int
	current     directorySearch
	rootInfo    os.FileInfo
	incomplete  bool
	expires     time.Time
	timer       *time.Timer
}

// A cursor never retains an open directory descriptor. Resume a partial read
// only if the same directory still has the same modification time.
type directorySearch struct {
	info        os.FileInfo
	offset      int64
	firstChild  int
	matches     []string
	after       string
	more, ready bool
}

func (fs *Filesystem) Search(ctx context.Context, req SearchRequest) (SearchPage, error) {
	req.Query = strings.TrimSpace(req.Query)
	n := utf8.RuneCountInString(req.Query)
	if n < 3 || n > 255 || strings.ContainsRune(req.Query, 0) || len(req.Cursor) > 256 ||
		!path.IsAbs(req.Directory) || path.Clean(req.Directory) != req.Directory ||
		len(req.Directory) > 4096 || strings.ContainsAny(req.Directory, "\x00\\") {
		return SearchPage{}, ErrSearchInvalid
	}
	if err := ctx.Err(); err != nil {
		return SearchPage{}, err
	}
	if !fs.searchLock.TryLock() {
		return SearchPage{}, ErrSearchBusy
	}
	defer fs.searchLock.Unlock()
	select {
	case searchSlots <- struct{}{}:
		defer func() { <-searchSlots }()
	default:
		return SearchPage{}, ErrSearchBusy
	}

	query := strings.ToLower(req.Query)
	s := &fileSearch{
		fs: fs, root: req.Directory, query: query,
		byPath: strings.Contains(query, "/"), queue: []string{req.Directory},
	}
	if req.Cursor != "" {
		searchMu.Lock()
		s = searchCursors[req.Cursor]
		if s == nil || s.fs != fs || s.root != req.Directory || s.query != query || time.Now().After(s.expires) {
			searchMu.Unlock()
			return SearchPage{}, ErrSearchExpired
		}
		delete(searchCursors, req.Cursor)
		s.timer.Stop()
		searchMu.Unlock()
		if s.queue[0] != s.root && !s.rootUnchanged() {
			return SearchPage{}, ErrSearchExpired
		}
	}

	page := SearchPage{Files: make([]Stat, 0, searchPageSize)}
	stop := time.Now().Add(searchTimeLimit)
	buf := make([]byte, 8192)
	for len(s.queue) > 0 && len(page.Files) < searchPageSize && time.Now().Before(stop) {
		if err := ctx.Err(); err != nil {
			return SearchPage{}, err
		}
		if err := s.visit(ctx, stop, buf, &page); err != nil {
			return SearchPage{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return SearchPage{}, err
	}
	if len(s.queue) > 0 {
		cursor := s.save()
		page.Cursor = &cursor
	}
	page.Incomplete = s.incomplete
	return page, nil
}

func (s *fileSearch) save() string {
	searchMu.Lock()
	defer searchMu.Unlock()
	if len(searchCursors) >= maxSearchCursors {
		var oldest string
		for token, other := range searchCursors {
			if oldest == "" || other.expires.Before(searchCursors[oldest].expires) {
				oldest = token
			}
		}
		searchCursors[oldest].timer.Stop()
		delete(searchCursors, oldest)
	}
	s.expires = time.Now().Add(searchCursorLifetime)
	token := uuid.NewString()
	searchCursors[token] = s
	s.timer = time.AfterFunc(searchCursorLifetime, func() {
		searchMu.Lock()
		delete(searchCursors, token)
		searchMu.Unlock()
	})
	return token
}

func (fs *Filesystem) invalidateSearchCursors() {
	searchMu.Lock()
	defer searchMu.Unlock()
	for token, other := range searchCursors {
		if other.fs == fs {
			other.timer.Stop()
			delete(searchCursors, token)
		}
	}
}

func (s *fileSearch) rootUnchanged() bool {
	dir, err := s.fs.openSearchDir(s.root)
	if err != nil {
		return false
	}
	defer dir.Close()
	info, err := dir.Stat()
	return err == nil && sameDirectory(s.rootInfo, info)
}

func sameDirectory(previous, current os.FileInfo) bool {
	return os.SameFile(previous, current) && previous.ModTime().Equal(current.ModTime())
}

// Opening one component at a time with O_NOFOLLOW prevents a symlink in
// any ancestor from redirecting the search, including after a page break.
func (fs *Filesystem) openSearchDir(name string) (ufs.File, error) {
	dir, err := fs.unixFS.OpenFile("/", ufs.O_DIRECTORY|ufs.O_RDONLY, 0)
	if err != nil || name == "/" {
		return dir, err
	}
	for component := range strings.SplitSeq(name[1:], "/") {
		next, err := fs.unixFS.OpenFileat(int(dir.Fd()), component, ufs.O_DIRECTORY|ufs.O_RDONLY, 0)
		_ = dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

func (s *fileSearch) visit(ctx context.Context, stop time.Time, buf []byte, page *SearchPage) error {
	parent := s.queue[0]
	d := &s.current
	dir, err := s.fs.openSearchDir(parent)
	if err != nil {
		if d.info != nil {
			return ErrSearchExpired
		}
		if parent == s.root {
			return ErrSearchDirectory
		}
		s.incomplete = true
		s.next()
		return nil
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if d.info == nil {
		d.info = info
		if parent == s.root {
			s.rootInfo = info
		}
		d.firstChild = len(s.queue)
	} else if !sameDirectory(d.info, info) {
		return ErrSearchExpired
	}
	fd := int(dir.Fd())
	if !d.ready {
		if d.offset != 0 {
			if _, err := unix.Seek(fd, d.offset, io.SeekStart); err != nil {
				return ErrSearchExpired
			}
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := unix.ReadDirent(fd, buf)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				s.incomplete = true
				break
			}
			if n == 0 {
				break
			}
			_, _, names := unix.ParseDirent(buf[:n], -1, nil)
			for _, name := range names {
				s.collect(fd, parent, name)
			}
			if time.Now().After(stop) {
				d.offset, err = unix.Seek(fd, 0, io.SeekCurrent)
				return err
			}
		}
		slices.Sort(s.queue[d.firstChild:])
		d.sortWindow()
		d.ready = true
	}
	for len(d.matches) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(page.Files) >= searchPageSize || time.Now().After(stop) {
			return nil
		}
		key := d.matches[0]
		d.matches = d.matches[1:]
		stat, err := s.fs.searchStat(fd, parent, key[1:])
		if err != nil {
			s.incomplete = true
		} else {
			page.Files = append(page.Files, stat)
		}
		if len(d.matches) == 0 && d.more {
			*d = directorySearch{info: info, firstChild: len(s.queue), after: key}
			return nil
		}
	}
	s.next()
	return nil
}

func (s *fileSearch) next() {
	if s.queue[0] != s.root {
		s.queueBytes -= len(s.queue[0]) + 16
	}
	s.queue[0] = ""
	s.queue = s.queue[1:]
	s.current = directorySearch{}
}

// Keep the alphabetically first window of matches. A larger directory is
// revisited from the last emitted sort key rather than truncating its results.
func (d *directorySearch) sortWindow() {
	slices.Sort(d.matches)
	if len(d.matches) > searchWindow {
		clear(d.matches[searchWindow:])
		d.matches = d.matches[:searchWindow]
		d.more = true
	}
}

func (s *fileSearch) collect(fd int, parent, name string) {
	if !utf8.ValidString(name) || strings.Contains(name, "\\") || len(parent)+len(name)+1 > 4096 {
		s.incomplete = true
		return
	}
	info, err := s.fs.unixFS.Lstatat(fd, name)
	if err != nil {
		s.incomplete = true
		return
	}
	d := &s.current
	target := name
	if s.byPath || info.IsDir() {
		full := path.Join(parent, name)
		if info.IsDir() && d.after == "" {
			if s.queueBytes+len(full)+16 > maxSearchQueueBytes {
				s.incomplete = true
			} else {
				s.queue = append(s.queue, full)
				s.queueBytes += len(full) + 16
			}
		}
		if s.byPath {
			target = full
		}
	}
	if !strings.Contains(strings.ToLower(target), s.query) {
		return
	}
	key := "1" + name
	if info.IsDir() {
		key = "0" + name
	}
	if key > d.after {
		d.matches = append(d.matches, key)
		if len(d.matches) == 2*searchWindow {
			d.sortWindow()
		}
	}
}

// Only matching regular files need MIME detection. O_NONBLOCK also handles
// a file being replaced with a pipe between lstat and open.
func (fs *Filesystem) searchStat(fd int, parent, name string) (Stat, error) {
	info, err := fs.unixFS.Lstatat(fd, name)
	if err != nil {
		return Stat{}, err
	}
	stat := Stat{FileInfo: info, Parent: parent, Mimetype: "application/octet-stream"}
	if info.IsDir() {
		stat.Mimetype = "inode/directory"
	} else if info.Mode().IsRegular() {
		f, err := fs.unixFS.OpenFileat(fd, name, ufs.O_RDONLY|unix.O_NONBLOCK, 0)
		if err != nil {
			return Stat{}, err
		}
		defer f.Close()
		if info, err = f.Stat(); err != nil || !info.Mode().IsRegular() {
			return Stat{}, ErrSearchExpired
		}
		mime, err := mimetype.DetectReader(f)
		if err != nil {
			return Stat{}, err
		}
		stat.Mimetype = mime.String()
	}
	return stat, nil
}
