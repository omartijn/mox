package jmapserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/message"
	"github.com/mjl-/mox/store"
)

// Properties returned by Email/parse when the request does not specify
// properties. ../rfc/8621:3373
var emailParseDefaultProperties = []string{"messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt", "hasAttachment", "preview", "bodyValues", "textBody", "htmlBody", "attachments"}

// emailParseResponse is the response for Email/parse. Nil maps and slices are
// sent as null. ../rfc/8621:3426
type emailParseResponse struct {
	AccountID   string                    `json:"accountId"`
	Parsed      map[string]map[string]any `json:"parsed"`
	NotParsable []string                  `json:"notParsable"`
	NotFound    []string                  `json:"notFound"`
}

// parsedBlob is a message from a blob, for Email/parse.
type parsedBlob struct {
	root  *message.Part
	size  int64
	close func()
}

// xopenParseBlob opens a blob as message: an uploaded message, a stored message,
// or an attached message (message/rfc822 or message/global part), possibly in an
// uploaded message. Other blobs, e.g. text parts, are not parsable, indicated by
// a nil root.
func (ar *apiRequest) xopenParseBlob(blobID string) (pb parsedBlob, found bool) {
	var root *message.Part
	var partID string
	var size int64
	var closef func()
	defer func() {
		if pb.root == nil && closef != nil {
			closef()
		}
	}()

	if path, xpartID, ok := parseUploadBlobID(ar.acc, blobID); ok {
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			return parsedBlob{}, false
		} else if err != nil {
			panic(fmt.Errorf("opening upload: %v", err))
		}
		closef = func() {
			err := f.Close()
			ar.log.Check(err, "closing upload")
		}
		fi, err := f.Stat()
		if err != nil {
			panic(fmt.Errorf("stat upload: %v", err))
		}
		size = fi.Size()
		p, err := message.Parse(ar.log.Logger, false, f)
		if err == nil {
			// Parse the subparts too.
			err = p.Walk(ar.log.Logger, nil)
		}
		if err != nil {
			ar.log.Debugx("parsing uploaded blob as message", err)
			return parsedBlob{}, true
		}
		root, partID = &p, xpartID
	} else if b, ok := parseBlobID(blobID); ok {
		var m store.Message
		err := ar.acc.DB.Read(ar.ctx, func(tx *bstore.Tx) error {
			m = store.Message{ID: b.MsgID}
			return tx.Get(&m)
		})
		if errors.Is(err, bstore.ErrAbsent) || err == nil && !messageVisible(m) {
			return parsedBlob{}, false
		} else if err != nil {
			panic(fmt.Errorf("get message: %v", err))
		}
		mr := ar.acc.MessageReader(m)
		closef = func() {
			err := mr.Close()
			ar.log.Check(err, "closing message reader")
		}
		p, err := m.LoadPart(mr)
		if err != nil {
			panic(fmt.Errorf("load message part: %v", err))
		}
		root, partID, size = &p, b.PartID, m.Size
	} else {
		return parsedBlob{}, false
	}

	if partID != "" {
		p, ok := findPart(root, partID)
		if !ok {
			return parsedBlob{}, false
		}
		if p.Message == nil {
			return parsedBlob{}, true
		}
		if err := p.SetMessageReaderAt(); err != nil {
			ar.log.Debugx("reading attached message", err)
			return parsedBlob{}, true
		}
		n, err := io.Copy(io.Discard, p.Reader())
		if err != nil {
			ar.log.Debugx("reading attached message for size", err)
			return parsedBlob{}, true
		}
		root, size = p.Message, n
	}
	return parsedBlob{root, size, closef}, true
}

// methodEmailParse implements Email/parse, returning email properties of
// messages in blobs, e.g. attached messages. ../rfc/8621:3343
func methodEmailParse(ar *apiRequest, args json.RawMessage) any {
	var req struct {
		AccountID           string   `json:"accountId"`
		BlobIDs             []string `json:"blobIds"`
		Properties          []string `json:"properties"`
		BodyProperties      []string `json:"bodyProperties"`
		FetchTextBodyValues bool     `json:"fetchTextBodyValues"`
		FetchHTMLBodyValues bool     `json:"fetchHTMLBodyValues"`
		FetchAllBodyValues  bool     `json:"fetchAllBodyValues"`
		MaxBodyValueBytes   int64    `json:"maxBodyValueBytes"`
	}
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	if req.Properties == nil {
		req.Properties = emailParseDefaultProperties
	}
	properties := xcheckEmailProperties(req.Properties)
	bodyProperties := xcheckBodyProperties(req.BodyProperties)
	if req.MaxBodyValueBytes < 0 {
		xmethodErrorf(jmap.ErrorInvalidArguments, "maxBodyValueBytes must be >= 0")
	}
	if len(req.BlobIDs) > maxObjectsInGet {
		xmethodErrorf(jmap.ErrorRequestTooLarge, "too many blob ids, max %d", maxObjectsInGet)
	}
	getReq := emailGetRequest{
		GetRequest:          jmap.GetRequest{AccountID: req.AccountID, Properties: properties},
		BodyProperties:      bodyProperties,
		FetchTextBodyValues: req.FetchTextBodyValues,
		FetchHTMLBodyValues: req.FetchHTMLBodyValues,
		FetchAllBodyValues:  req.FetchAllBodyValues,
		MaxBodyValueBytes:   req.MaxBodyValueBytes,
	}

	resp := emailParseResponse{AccountID: ar.accountID}
	parsed := map[string]map[string]any{}
	var done []string
	for _, blobID := range req.BlobIDs {
		if slices.Contains(done, blobID) {
			continue
		}
		done = append(done, blobID)

		pb, found := ar.xopenParseBlob(blobID)
		if !found {
			resp.NotFound = append(resp.NotFound, blobID)
			continue
		} else if pb.root == nil {
			resp.NotParsable = append(resp.NotParsable, blobID)
			continue
		}
		func() {
			defer pb.close()
			ed := &emailData{ar: ar, part: pb.root}
			defer ed.close()
			parsed[blobID] = ed.props(nil, blobID, pb.size, getReq, properties, bodyProperties)
		}()
	}
	if len(parsed) > 0 {
		resp.Parsed = parsed
	}
	return resp
}
