package files

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"goCloudStorage/db"
	"goCloudStorage/storage"
	"io"
	"log"
	"os"
	"strings"
	"time"
)

// VerifyContent checks the physical backing before a fast upload or deduplication hit.
func VerifyContent(ctx context.Context, hash string, size int64) error {
	existing, err := db.LookupContent(ctx, hash)
	if err == nil {
		if existing.Size != size {
			return db.ErrConflict
		}
		// A dangling content record must not replace a working file.
		store := storage.Store()
		key, remote, err := store.ObjectKey(existing.Addr)
		if err != nil {
			return err
		}
		if remote {
			obj, err := store.HeadObject(ctx, key)
			if err != nil {
				return err
			}
			if obj.Size != size {
				return db.ErrConflict
			}
		} else {
			stat, err := os.Stat(existing.Addr)
			if err != nil {
				return err
			}
			if !stat.Mode().IsRegular() || stat.Size() != size {
				return db.ErrConflict
			}
		}
		return nil
	}

	return err
}

// Stage writes a seekable stream only when the hash isn't already present.
// A racing deletion is detected by Content under the transaction's row lock.
func Stage(ctx context.Context, hash string, size int64, body io.ReadSeeker, typ string) (db.StoredFile, error) {
	f := db.StoredFile{Hash: hash, Size: size}
	err := VerifyContent(ctx, hash, size)
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return f, err
	}
	key := "objects/" + hash + "/" + rand.Text()
	s := storage.Store()
	f.Addr = s.Address(key)
	if err = db.Track(ctx, f); err != nil {
		return f, err
	}
	if _, err = body.Seek(0, io.SeekStart); err == nil {
		err = s.PutObject(ctx, key, body, size, typ)
	}
	return f, err
}

// Finish is safe even if the commit response was lost: adoption removed the
// intent atomically. A failed scheduling call is recovered at startup.
func Finish(f db.StoredFile) {
	if f.Addr == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.Schedule(ctx, f.Addr); err != nil {
		log.Print("object cleanup scheduling failed")
	}
}

func StartCleanup(ctx context.Context) error {
	// Single writer process. No new uploads have started yet.
	if _, err := db.DBConn().ExecContext(ctx, "UPDATE tbl_object_gc SET due='1970-01-01' WHERE due IS NULL"); err != nil {
		return err
	}
	go func() {
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			if err := Collect(ctx); err != nil && ctx.Err() == nil {
				log.Print("object cleanup will retry")
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return nil
}

func Collect(ctx context.Context) error {
	conn := db.DBConn()
	rows, err := conn.QueryContext(ctx, "SELECT addr,file_sha FROM tbl_object_gc WHERE due<=UTC_TIMESTAMP() ORDER BY due LIMIT 100")
	if err != nil {
		return err
	}
	var batch []db.StoredFile
	for rows.Next() {
		var f db.StoredFile
		if err = rows.Scan(&f.Addr, &f.Hash); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, f)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, f := range batch {
		if err = collectOne(ctx, f); err != nil {
			if _, err = conn.ExecContext(ctx, "UPDATE tbl_object_gc SET due=UTC_TIMESTAMP()+INTERVAL 1 MINUTE WHERE addr=?", f.Addr); err != nil {
				return err
			}
			log.Print("object deletion deferred")
		}
	}
	return nil
}

func collectOne(parent context.Context, f db.StoredFile) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	conn := db.DBConn()
	var live bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tbl_file WHERE file_sha=? AND BINARY file_addr=?)", f.Hash, f.Addr).Scan(&live); err != nil {
		return err
	}
	if !live {
		store := storage.Store()
		key, remote, err := store.ObjectKey(f.Addr)
		if err != nil {
			return err
		}
		if remote {
			if !strings.HasPrefix(key, "objects/"+f.Hash+"/") {
				if err = conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tbl_file WHERE BINARY file_addr=?)", f.Addr).Scan(&live); err != nil {
					return err
				}
			}
			if !live {
				err = store.DeleteObject(ctx, key)
			}
		} else {
			err = os.Remove(f.Addr)
			if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		}
		if err != nil {
			return err
		}
	}
	_, err := conn.ExecContext(ctx, "DELETE FROM tbl_object_gc WHERE addr=?", f.Addr)
	return err
}
