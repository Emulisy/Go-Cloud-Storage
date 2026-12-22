package handler

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"goCloudStorage/auth"
	"goCloudStorage/db"
	"goCloudStorage/files"
	"goCloudStorage/util"
	"log"
	"net/http"
	"strconv"
	"strings"
)

// UploadHandler displays the upload page and accepts file uploads.
func UploadHandler(w http.ResponseWriter, r *http.Request, user auth.User) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// 1. Receive the file from the request.
	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "invalid file upload", http.StatusBadRequest)
		return
	}
	defer r.MultipartForm.RemoveAll()
	defer file.Close()

	// 2. Construct metadata and calculate hash.
	originalFileName := strings.TrimSpace(header.Filename)
	if originalFileName == "" || len(originalFileName) > 255 {
		http.Error(w, "invalid filename", http.StatusBadRequest)
		return
	}

	sha256, err := util.CalculateSHA256(file)
	if err != nil {
		http.Error(w, "failed to hash uploaded file", http.StatusInternalServerError)
		return
	}
	storedFile, err := files.Stage(r.Context(), sha256, header.Size, file, header.Header.Get("Content-Type"))
	defer files.Finish(storedFile)
	if err == nil {
		err = files.Add(r.Context(), user.UserID, originalFileName, storedFile)
	}
	if err != nil {
		if writeConflict(w, err) {
			return
		}
		log.Print("failed to store uploaded file")
		http.Error(w, "failed to save uploaded file", 500)
		return
	}

	// 3. Return the upload result.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte("SUCCESS"))
}

// TryFastUploadHandler checks whether existing content can be reused.
func TryFastUploadHandler(w http.ResponseWriter, r *http.Request, user auth.User) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// 1. Parse the request.
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}

	fileHash := strings.ToLower(strings.TrimSpace(r.PostForm.Get("filehash")))
	fileName := strings.TrimSpace(r.PostForm.Get("filename"))
	fileSize, err := strconv.ParseInt(r.PostForm.Get("filesize"), 10, 64)

	// 2. Validate file metadata.
	if fileName == "" || len(fileName) > 255 {
		http.Error(w, "invalid filename", http.StatusBadRequest)
		return
	}

	if len(fileHash) != 64 {
		http.Error(w, "invalid file hash", http.StatusBadRequest)
		return
	}

	if _, err := hex.DecodeString(fileHash); err != nil {
		http.Error(w, "invalid file hash", http.StatusBadRequest)
		return
	}

	if err != nil || fileSize <= 0 {
		http.Error(w, "invalid file size", http.StatusBadRequest)
		return
	}

	// 3. Try fast upload.
	reused, err := tryFastUpload(
		r.Context(),
		user.UserID,
		fileName,
		fileHash,
		fileSize,
	)
	if err != nil {
		if writeConflict(w, err) {
			return
		}
		log.Printf("failed to reuse uploaded file: %v", err)
		http.Error(w, "failed to check stored file", http.StatusInternalServerError)
		return
	}

	// 4. Return the upload result.
	w.Header().Set("Content-Type", "application/json")

	if reused {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"reused": true,
			"status": "completed",
		})
		return
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"reused": false,
		"status": "upload_required",
	})
}

// tryFastUpload links existing content to the user without storing it again.
func tryFastUpload(ctx context.Context, userID int64, originalFileName string, fileHash string, fileSize int64) (bool, error) {
	err := files.VerifyContent(ctx, fileHash, fileSize)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look up stored file: %w", err)
	}

	if err := files.Add(ctx, userID, originalFileName, db.StoredFile{Hash: fileHash, Size: fileSize}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("associate stored file with user: %w", err)
	}

	return true, nil
}
