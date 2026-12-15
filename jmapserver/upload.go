package jmapserver

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/mlog"
	"github.com/mjl-/mox/store"
)

// Uploaded blobs are stored as files in the account directory, named after the
// hash of their content. Identical content results in the same blob id, which is
// allowed. ../rfc/8620:3334
//
// Uploads are removed a day after they were last uploaded. Clients are expected
// to use a blob soon after uploading it, e.g. for an attachment of a draft message.
// The data is copied into the message that references it. ../rfc/8620:3337

const prefixUpload = "u"

var (
	uploadExpiration = 24 * time.Hour

	// Total size of uploads kept for an account, as multiple of the maximum upload
	// size.
	uploadMaxTotalFactor int64 = 10
)

var uploadLimiter = newConcurrencyLimiter(maxConcurrentUpload)

func uploadDir(acc *store.Account) string {
	return filepath.Join(acc.Dir, "jmapupload")
}

// parseUploadBlobID returns the path to the uploaded blob, if the id is valid.
// Blob ids for parts of an uploaded message, as returned by Email/parse, have an
// underscore and the part id after the hash. The part id has dots.
func parseUploadBlobID(acc *store.Account, blobID string) (path, partID string, ok bool) {
	h, ok := strings.CutPrefix(blobID, prefixUpload)
	h, partStr, hasPart := strings.Cut(h, "_")
	if !ok || len(h) != 32 || strings.Trim(h, "0123456789abcdef") != "" {
		return "", "", false
	}
	if hasPart {
		if partID, ok = parseBlobPartID(partStr); !ok {
			return "", "", false
		}
	}
	return filepath.Join(uploadDir(acc), h), partID, true
}

// cleanupUploads removes expired uploads, and returns the total size of the
// remaining uploads.
func cleanupUploads(log mlog.Log, dir string, now time.Time) (int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return 0, err
	}
	var total int64
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return 0, err
		}
		if now.Sub(fi.ModTime()) > uploadExpiration {
			err := os.Remove(filepath.Join(dir, e.Name()))
			log.Check(err, "removing expired upload")
			continue
		}
		total += fi.Size()
	}
	return total, nil
}

// serveUpload stores the request body as blob. The path is
// /upload/{accountId}/. ../rfc/8620:3288
func (s server) serveUpload(log mlog.Log, w http.ResponseWriter, r *http.Request, acc *store.Account, loginAddress string) {
	if r.Method != "POST" {
		metricResults.WithLabelValues("upload", "error").Inc()
		w.Header().Set("Allow", "POST")
		http.Error(w, "405 - method not allowed - use post", http.StatusMethodNotAllowed)
		return
	}

	problem := func(typ string, status int, limit, format string, args ...any) {
		writeProblem(log, w, "upload", jmap.ProblemDetails{Type: typ, Status: status, Limit: limit, Detail: fmt.Sprintf(format, args...)})
	}

	t := strings.Split(strings.TrimPrefix(r.URL.Path, "/upload/"), "/")
	if len(t) != 2 || t[1] != "" {
		problem("about:blank", http.StatusNotFound, "", "path must be /upload/{accountId}/")
		return
	}
	if t[0] != accountID(acc.Name) {
		problem("about:blank", http.StatusNotFound, "", "unknown account")
		return
	}

	if !uploadLimiter.acquire(acc.Name) {
		problem(jmap.ProblemLimit, http.StatusBadRequest, "maxConcurrentUpload", "too many concurrent uploads, max %d", maxConcurrentUpload)
		return
	}
	defer uploadLimiter.release(acc.Name)

	// The type is only returned in the response.
	ctype := "application/octet-stream"
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mt, params, err := mime.ParseMediaType(ct)
		if err == nil && strings.Contains(mt, "/") {
			ctype = mime.FormatMediaType(mt, params)
		}
	}

	if r.ContentLength > s.maxMsgSize {
		problem(jmap.ProblemLimit, http.StatusRequestEntityTooLarge, "maxSizeUpload", "upload too large, max %d bytes", s.maxMsgSize)
		return
	}

	dir := uploadDir(acc)
	total, err := cleanupUploads(log, dir, time.Now())
	if err != nil {
		panic(fmt.Errorf("cleaning up uploads: %v", err))
	}
	if total >= uploadMaxTotalFactor*s.maxMsgSize {
		problem("about:blank", http.StatusInsufficientStorage, "", "too much uploaded data, try again later")
		return
	}

	err = os.MkdirAll(dir, 0770)
	if err != nil {
		panic(fmt.Errorf("creating upload directory: %v", err))
	}
	f, err := os.CreateTemp(dir, "tmp-*")
	if err != nil {
		panic(fmt.Errorf("creating upload file: %v", err))
	}
	defer func() {
		if f != nil {
			err := f.Close()
			log.Check(err, "closing upload file")
			err = os.Remove(f.Name())
			log.Check(err, "removing upload file")
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), http.MaxBytesReader(w, r.Body, s.maxMsgSize))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			problem(jmap.ProblemLimit, http.StatusRequestEntityTooLarge, "maxSizeUpload", "upload too large, max %d bytes", s.maxMsgSize)
		} else {
			log.Debugx("reading upload", err)
			problem("about:blank", http.StatusBadRequest, "", "reading upload: %v", err)
		}
		return
	}
	err = f.Sync()
	if err != nil {
		panic(fmt.Errorf("sync upload file: %v", err))
	}
	if err := f.Close(); err != nil {
		panic(fmt.Errorf("closing upload file: %v", err))
	}
	id := hex.EncodeToString(h.Sum(nil)[:16])
	// Replaces an existing upload with the same content, extending its lifetime.
	if err := os.Rename(f.Name(), filepath.Join(dir, id)); err != nil {
		panic(fmt.Errorf("renaming upload file: %v", err))
	}
	f = nil

	resp := struct {
		AccountID string `json:"accountId"`
		BlobID    string `json:"blobId"`
		Type      string `json:"type"`
		Size      int64  `json:"size"`
	}{accountID(acc.Name), prefixUpload + id, ctype, n}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	err = json.NewEncoder(w).Encode(resp)
	log.Check(err, "writing upload response")
	metricResults.WithLabelValues("upload", "ok").Inc()
}
