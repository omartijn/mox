package jmapserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/message"
	"github.com/mjl-/mox/mlog"
	"github.com/mjl-/mox/store"
)

// blob is a resolved blob id: a message, and optionally a part in it.
type blob struct {
	MsgID  int64
	PartID string // Empty for the whole message. Otherwise e.g. "1.2".
}

// parseBlobID parses a blob id: "b" with the message id for the raw message, and
// optionally "_" followed by the part id with underscores instead of dots.
func parseBlobID(s string) (blob, bool) {
	msgIDStr, partStr, hasPart := strings.Cut(s, "_")
	msgID, ok := parseID(prefixBlob, msgIDStr)
	if !ok {
		return blob{}, false
	}
	if !hasPart {
		return blob{MsgID: msgID}, true
	}
	partID, ok := parseBlobPartID(partStr)
	return blob{msgID, partID}, ok
}

// parseBlobPartID parses the part of a blob id after the first underscore,
// returning a part id with dots, e.g. "1.2" for "1_2".
func parseBlobPartID(s string) (string, bool) {
	l := strings.Split(s, "_")
	for _, t := range l {
		// Canonical positive numbers only, so there is one blob id per blob.
		if t == "" || t[0] == '0' || strings.Trim(t, "0123456789") != "" || len(t) > 9 {
			return "", false
		}
	}
	return strings.Join(l, "."), true
}

// findPart returns the part for a part id as returned by bodyStructure. The root
// of a message that is not multipart has part id "1". Part ids continue into
// attached messages (message/rfc822 or message/global parts), relative to the
// attached message, e.g. "2.1" for the body of a single-part message attached as
// part 2. This allows downloading parts of messages from Email/parse.
func findPart(root *message.Part, partID string) (*message.Part, bool) {
	l := strings.Split(partID, ".")
	p := root
	for {
		// p is the root of a message.
		if p.MediaType != "MULTIPART" {
			if l[0] != "1" {
				return nil, false
			}
			l = l[1:]
		}
		for len(l) > 0 && p.MediaType == "MULTIPART" {
			i, err := strconv.Atoi(l[0])
			if err != nil || i <= 0 || i > len(p.Parts) {
				return nil, false
			}
			p = &p.Parts[i-1]
			l = l[1:]
		}
		if len(l) == 0 {
			break
		}
		// More part ids, p must be an attached message.
		if p.Message == nil {
			return nil, false
		}
		if err := p.SetMessageReaderAt(); err != nil {
			return nil, false
		}
		p = p.Message
	}
	if p.MediaType == "MULTIPART" {
		return nil, false // Multiparts have no blob.
	}
	return p, true
}

// serveDownload serves the contents of a blob. The path is
// /download/{accountId}/{blobId}/{name}?accept={type}. ../rfc/8620:3350
func (s server) serveDownload(log mlog.Log, w http.ResponseWriter, r *http.Request, acc *store.Account, loginAddress string) {
	if r.Method != "GET" && r.Method != "HEAD" {
		metricResults.WithLabelValues("download", "error").Inc()
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "405 - method not allowed - use get", http.StatusMethodNotAllowed)
		return
	}

	problem := func(status int, format string, args ...any) {
		writeProblem(log, w, "download", jmap.ProblemDetails{Type: "about:blank", Status: status, Detail: fmt.Sprintf(format, args...)})
	}

	// The name can contain encoded slashes, so we split the escaped path.
	t := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/download/"), "/")
	if len(t) != 3 {
		problem(http.StatusNotFound, "path must be /download/{accountId}/{blobId}/{name}")
		return
	}
	var elems [3]string
	for i, e := range t {
		var err error
		elems[i], err = url.PathUnescape(e)
		if err != nil {
			problem(http.StatusBadRequest, "bad path element: %v", err)
			return
		}
	}
	accID, blobID, name := elems[0], elems[1], elems[2]
	if accID != accountID(acc.Name) {
		problem(http.StatusNotFound, "unknown account")
		return
	}
	// The type is only used for the response Content-Type. Default to something safe.
	ctype := "application/octet-stream"
	if accept := r.URL.Query().Get("accept"); accept != "" {
		mt, params, err := mime.ParseMediaType(accept)
		if err == nil && strings.Contains(mt, "/") {
			ctype = mime.FormatMediaType(mt, params)
		}
	}

	content, ok := openBlob(r.Context(), log, acc, blobID)
	if !ok {
		problem(http.StatusNotFound, "blob not found")
		return
	}
	defer content.close()

	h := w.Header()
	h.Set("Content-Type", ctype)
	// Content is immutable for a blob id. ../rfc/8620:3387
	h.Set("Cache-Control", "private, immutable, max-age=31536000")
	// The name must be used as filename if we set a Content-Disposition. We always
	// set it, with attachment, so browsers don't render content as coming from our
	// origin. ../rfc/8620:3380
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	// In case the content is opened in a browser anyway, prevent scripts and loading
	// resources.
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	if content.size >= 0 {
		h.Set("Content-Length", fmt.Sprintf("%d", content.size))
	}
	h.Set("Last-Modified", content.modified.UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
	if r.Method == "HEAD" {
		metricResults.WithLabelValues("download", "ok").Inc()
		return
	}
	start := time.Now()
	n, err := io.Copy(w, content.reader)
	if err != nil {
		// Client may have gone away, or message file could not be read. Headers are
		// already sent, we can only stop.
		log.Debugx("writing blob", err, slog.Int64("written", n), slog.Duration("duration", time.Since(start)))
		metricResults.WithLabelValues("download", "error").Inc()
		return
	}
	metricResults.WithLabelValues("download", "ok").Inc()
}

// blobContent is the data of an opened blob.
type blobContent struct {
	reader   io.Reader
	size     int64 // -1 if not known.
	modified time.Time
	close    func()
}

// openBlob opens a blob: an uploaded blob, a message, or a part of a message. The
// content of message parts is decoded. If the blob doesn't exist, false is
// returned. The blob must be closed by the caller.
func openBlob(ctx context.Context, log mlog.Log, acc *store.Account, blobID string) (blobContent, bool) {
	if path, partID, ok := parseUploadBlobID(acc, blobID); ok {
		f, err := os.Open(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Errorx("opening upload", err)
			}
			return blobContent{}, false
		}
		closef := func() {
			err := f.Close()
			log.Check(err, "closing upload")
		}
		fi, err := f.Stat()
		if err != nil {
			closef()
			panic(fmt.Errorf("stat upload: %v", err))
		}
		if partID == "" {
			return blobContent{f, fi.Size(), fi.ModTime(), closef}, true
		}
		// Part of an uploaded message, e.g. from Email/parse.
		root, err := message.Parse(log.Logger, false, f)
		if err == nil {
			err = root.Walk(log.Logger, nil)
		}
		if err != nil {
			closef()
			return blobContent{}, false
		}
		p, ok := findPart(&root, partID)
		if !ok {
			closef()
			return blobContent{}, false
		}
		return blobContent{p.Reader(), -1, fi.ModTime(), closef}, true
	}

	b, ok := parseBlobID(blobID)
	if !ok {
		return blobContent{}, false
	}
	var m store.Message
	err := acc.DB.Read(ctx, func(tx *bstore.Tx) error {
		m = store.Message{ID: b.MsgID}
		return tx.Get(&m)
	})
	if err == nil && !messageVisible(m) {
		err = bstore.ErrAbsent
	}
	if errors.Is(err, bstore.ErrAbsent) {
		return blobContent{}, false
	} else if err != nil {
		panic(fmt.Errorf("get message: %v", err))
	}

	mr := acc.MessageReader(m)
	closemr := func() {
		err := mr.Close()
		log.Check(err, "closing message reader")
	}
	if b.PartID == "" {
		return blobContent{io.NewSectionReader(mr, 0, m.Size), m.Size, m.Received, closemr}, true
	}
	root, err := m.LoadPart(mr)
	if err != nil {
		closemr()
		panic(fmt.Errorf("load message part: %v", err))
	}
	p, ok := findPart(&root, b.PartID)
	if !ok {
		closemr()
		return blobContent{}, false
	}
	// We don't set the size, the decoded size is not guaranteed to match exactly for
	// malformed messages.
	return blobContent{p.Reader(), -1, m.Received, closemr}, true
}
