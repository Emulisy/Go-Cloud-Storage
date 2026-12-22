package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"
)

var ErrUserFileNotFound = errors.New("user file not found")

type UserFile struct {
	ID          int64  `json:"id"`
	UserID      int64  `json:"userId,string"`
	FileHash    string `json:"fileHash"`
	FileName    string `json:"fileName"`
	FileSize    int64  `json:"fileSize"`
	UploadAt    string `json:"uploadAt"`
	LastUpdated string `json:"lastUpdated"`
}

// UserFileDownload contains the user-specific name and shared storage address.
type UserFileDownload struct {
	FileName string
	FileAddr string
}

// StoredFile describes shared content stored once in tbl_file.
type StoredFile struct {
	Hash string
	Size int64
	Addr string
}

// LookupContent looks up active shared content by hash.
func LookupContent(ctx context.Context, fileHash string) (*StoredFile, error) {
	conn := DBConn()
	if conn == nil {
		return nil, fmt.Errorf("get stored file: database is not initialized")
	}

	stored := &StoredFile{}
	err := conn.QueryRowContext(ctx,
		`SELECT file_sha, file_size, file_addr
		 FROM tbl_file
		 WHERE file_sha = ? AND status = 1
		 LIMIT 1`,
		fileHash,
	).Scan(
		&stored.Hash,
		&stored.Size,
		&stored.Addr,
	)
	if err != nil {
		return nil, fmt.Errorf("get stored file: %w", err)
	}

	return stored, nil
}

// ListUserFiles returns active file records belonging to one user.
func ListUserFiles(userID int64, page int, pageSize int) ([]UserFile, error) {
	if page < 1 || pageSize < 1 || page-1 > math.MaxInt/pageSize {
		return nil, fmt.Errorf("query user files: invalid page or page size")
	}

	conn := DBConn()
	if conn == nil {
		return nil, fmt.Errorf("query user files: database is not initialized")
	}

	if userID < 1 {
		return nil, ErrInvalidCredentials
	}

	query := `
		SELECT
			f.id,
			u.id,
			f.file_sha256,
			f.file_name,
			f.file_size,
			f.upload_at,
			f.last_update
		FROM tbl_user_file AS f
		INNER JOIN tbl_user AS u
			ON f.user_id = u.id
		WHERE f.user_id = ?
			AND f.status = 0
			AND u.status = 0
		ORDER BY f.upload_at DESC, f.id DESC
		LIMIT ? OFFSET ?
	`

	rows, err := conn.Query(query, userID, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, fmt.Errorf("query user files: %w", err)
	}
	defer rows.Close()

	files := make([]UserFile, 0)

	for rows.Next() {
		var file UserFile
		var uploadAt, lastUpdated sql.NullTime

		if err := rows.Scan(
			&file.ID,
			&file.UserID,
			&file.FileHash,
			&file.FileName,
			&file.FileSize,
			&uploadAt,
			&lastUpdated,
		); err != nil {
			return nil, fmt.Errorf("scan user file: %w", err)
		}

		if uploadAt.Valid {
			file.UploadAt = uploadAt.Time.Format(time.RFC3339)
		}
		if lastUpdated.Valid {
			file.LastUpdated = lastUpdated.Time.Format(time.RFC3339)
		}

		files = append(files, file)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user files: %w", err)
	}

	return files, nil
}

// GetUserFileDownload returns download details only when userID owns userFileID.
func GetUserFileDownload(userID int64, userFileID int64) (*UserFileDownload, error) {
	if userID < 1 || userFileID < 1 {
		return nil, ErrUserFileNotFound
	}

	conn := DBConn()
	if conn == nil {
		return nil, fmt.Errorf("get user file download: database is not initialized")
	}

	query := `
		SELECT uf.file_name, f.file_addr
		FROM tbl_user_file AS uf
		INNER JOIN tbl_file AS f
			ON f.file_sha = uf.file_sha256
		WHERE uf.id = ?
			AND uf.user_id = ?
			AND uf.status = 0
			AND f.status = 1
		LIMIT 1
	`

	download := &UserFileDownload{}
	err := conn.QueryRow(query, userFileID, userID).Scan(
		&download.FileName,
		&download.FileAddr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserFileNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user file download: %w", err)
	}

	return download, nil
}
