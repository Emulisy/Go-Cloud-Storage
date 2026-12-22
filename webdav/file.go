package webdav

import (
	"context"
	"encoding/hex"
	"fmt"
	"goCloudStorage/files"
	"goCloudStorage/storage"
	"hash"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	dav "golang.org/x/net/webdav"
)

const maxUpload int64 = 5 << 30

type file struct {
	fs     *filesystem
	ctx    context.Context
	p      string
	meta   info
	off    int64
	reader io.ReadCloser
	end    int64
	tmp    *os.File
	hash   hash.Hash
	closed bool
	index  int
}

var _ dav.File = (*file)(nil)

func (f *file) Stat() (os.FileInfo, error) {
	if f.closed {
		return nil, os.ErrClosed
	}
	return f.meta, nil
}
func (f *file) Readdir(n int) ([]os.FileInfo, error) {
	if f.closed {
		return nil, os.ErrClosed
	}
	if !f.meta.Dir() {
		return nil, os.ErrInvalid
	}
	entries, ok := f.fs.lists[f.p]
	if !ok {
		return nil, os.ErrInvalid
	}
	list := entries[f.index:]
	if n > 0 && len(list) == 0 {
		return nil, io.EOF
	}
	if n > 0 && n < len(list) {
		list = list[:n]
	}
	f.index += len(list)
	return list, nil
}
func (f *file) open(end int64) error {
	s := storage.Store()
	key, remote, err := s.ObjectKey(f.meta.Addr)
	if err != nil {
		return err
	}
	if !remote {
		// Read legacy records only. New content is always written to MinIO.
		local, err := os.Open(f.meta.Addr)
		if err != nil {
			return err
		}
		if _, err = local.Seek(f.off, io.SeekStart); err != nil {
			local.Close()
			return err
		}
		f.reader = local
		return nil
	}
	rng := ""
	if end >= f.off {
		rng = fmt.Sprintf("bytes=%d-%d", f.off, end)
	} else if f.off > 0 {
		rng = fmt.Sprintf("bytes=%d-", f.off)
	}
	obj, err := s.GetRange(f.ctx, key, rng)
	if err == nil {
		f.reader = obj.Body
	}
	return err
}
func (f *file) Read(p []byte) (int, error) {
	if f.closed {
		return 0, os.ErrClosed
	}
	if f.meta.Dir() || f.tmp != nil {
		return 0, os.ErrInvalid
	}
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	if f.off >= f.meta.Size() {
		return 0, io.EOF
	}
	if f.reader == nil {
		if err := f.open(f.end); err != nil {
			return 0, err
		}
	}
	n, err := f.reader.Read(p)
	f.off += int64(n)
	return n, err
}
func (f *file) Seek(off int64, whence int) (int64, error) {
	if f.closed {
		return 0, os.ErrClosed
	}
	if f.meta.Dir() || f.tmp != nil {
		return 0, os.ErrInvalid
	}
	switch whence {
	case io.SeekCurrent:
		off += f.off
	case io.SeekEnd:
		off += f.meta.Size()
	case io.SeekStart:
	default:
		return 0, os.ErrInvalid
	}
	if off < 0 {
		return 0, os.ErrInvalid
	}
	if off != f.off && f.reader != nil {
		f.reader.Close()
		f.reader = nil
	}
	f.off = off
	return off, nil
}
func (f *file) Write(p []byte) (int, error) {
	if f.closed {
		return 0, os.ErrClosed
	}
	if f.tmp == nil {
		return 0, os.ErrPermission
	}
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > maxUpload-f.off {
		return 0, os.ErrInvalid
	}
	n, err := f.tmp.Write(p)
	f.hash.Write(p[:n])
	f.off += int64(n)
	f.meta.Entry.Size = f.off
	return n, err
}

// Only a successful request body copy can call commit. Close never publishes.
func (f *file) commit() error {
	typ, _ := f.meta.ContentType(f.ctx)
	data, err := files.Stage(f.ctx, hex.EncodeToString(f.hash.Sum(nil)), f.off, f.tmp, typ)
	defer files.Finish(data)
	if err != nil {
		return err
	}
	c := f.fs.change
	c.Method = "PUT"
	c.Source = f.p
	c.Content = data
	if err = f.fs.apply(f.ctx, c); err == nil {
		f.meta.Hash = data.Hash
	}
	return err
}
func (f *file) Close() error {
	if f.closed {
		return nil
	}
	f.closed = true
	if f.tmp != nil {
		err := f.tmp.Close()
		if removeErr := os.Remove(f.tmp.Name()); err == nil {
			err = removeErr
		}
		return err
	}
	if f.reader != nil {
		return f.reader.Close()
	}
	return nil
}

// ServeContent resolves HTTP preconditions and ranges before WriteHeader.
// Delay a successful GET until the first byte so an unavailable bucket cannot
// result in a successful but truncated response. HEAD never touches MinIO.
type download struct {
	http.ResponseWriter
	f      *file
	status int
}

func (d *download) WriteHeader(status int) {
	if (status == 200 || status == 206) && d.Header().Get("Content-Length") != "0" {
		d.status = status
		if d.Header().Get("Content-Range") != "" {
			if n, err := strconv.ParseInt(d.Header().Get("Content-Length"), 10, 64); err == nil {
				d.f.end = d.f.off + n - 1
			}
		}
		return
	}
	d.ResponseWriter.WriteHeader(status)
}
func (d *download) Write(p []byte) (int, error) {
	if d.status != 0 {
		d.ResponseWriter.WriteHeader(d.status)
		d.status = 0
	}
	return d.ResponseWriter.Write(p)
}

func (fs *filesystem) serveFile(w http.ResponseWriter, r *http.Request, p string, fi info) {
	if fi.Dir() {
		http.Error(w, "use PROPFIND for collections", 405)
		return
	}
	f, err := fs.OpenFile(r.Context(), p, os.O_RDONLY, 0)
	if err != nil {
		fail(w, err)
		return
	}
	defer f.Close()
	tag, _ := fi.ETag(r.Context())
	typ, _ := fi.ContentType(r.Context())
	w.Header().Set("Content-Type", typ)
	w.Header().Set("ETag", tag)
	if strings.Count(r.Header.Get("Range"), ",") > 15 {
		http.Error(w, "too many ranges", 416)
		return
	}
	d := &download{ResponseWriter: w, f: f.(*file)}
	var out http.ResponseWriter = d
	if r.Method == "HEAD" {
		out = w
	}
	http.ServeContent(out, r, fi.Name(), fi.ModTime(), f)
	if d.status != 0 {
		for _, name := range []string{"ETag", "Last-Modified", "Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
			w.Header().Del(name)
		}
		http.Error(w, "object storage unavailable", http.StatusBadGateway)
	}
}
