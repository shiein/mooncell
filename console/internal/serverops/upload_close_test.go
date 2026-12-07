package serverops

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

type closeFailWriter struct {
	sftp.FileWriter
	count atomic.Int32
}

func (h *closeFailWriter) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	w, err := h.FileWriter.Filewrite(r)
	if err != nil {
		return nil, err
	}
	return &closeFailFile{WriterAt: w, count: &h.count}, nil
}

type closeFailFile struct {
	io.WriterAt
	wrote bool
	count *atomic.Int32
}

func (f *closeFailFile) WriteAt(p []byte, off int64) (int, error) {
	n, err := f.WriterAt.WriteAt(p, off)
	if n > 0 {
		f.wrote = true
	}
	return n, err
}
func (f *closeFailFile) Close() error {
	if c, ok := f.WriterAt.(io.Closer); ok {
		if err := c.Close(); err != nil {
			return err
		}
	}
	if f.wrote {
		f.count.Add(1)
		return errors.New("fixture: delayed storage write failure on close")
	}
	return nil
}
func TestSFTPFailedCloseDoesNotConfirmUploadChunk(t *testing.T) {
	db := openTestDB(t)
	s := NewService(db, Config{})
	if err := createResource(db, ServerResource{ID: "r", Name: "fixture", Host: "fixture", Port: 22, Username: "op", CreatedBy: "op"}); err != nil {
		t.Fatal(err)
	}
	c, d := net.Pipe()
	defer c.Close()
	defer d.Close()
	handlers := sftp.InMemHandler()
	failing := &closeFailWriter{FileWriter: handlers.FilePut}
	handlers.FilePut = failing
	server := sftp.NewRequestServer(d, handlers)
	defer server.Close()
	go func() { _ = server.Serve() }()
	client, err := sftp.NewClientPipe(c, c)
	if err != nil {
		t.Fatal(err)
	}
	session := &Session{ID: "s", ResourceID: "r", Username: "op", LoginSessionID: "login", ctx: t.Context(), ExpiresAt: time.Now().Add(time.Hour), sftp: client}
	s.sess.Register(session)
	defer session.Close()
	request := func(method, url string, body []byte, tid string, handle http.HandlerFunc) *httptest.ResponseRecorder {
		r := WithSession(httptest.NewRequest(method, url, bytes.NewReader(body)), "op", "admin", "login")
		r.SetPathValue("id", "r")
		r.SetPathValue("sid", "s")
		r.SetPathValue("tid", tid)
		if method == "PUT" {
			r.Header.Set("X-Chunk-SHA256", fmt.Sprintf("%x", sha256.Sum256(body)))
		}
		w := httptest.NewRecorder()
		handle(w, r)
		return w
	}
	init := request("POST", "/", []byte("{\"directory\":\"/\",\"filename\":\"result.csv\",\"size\":3}"), "", s.InitUpload)
	var transfer UploadInitResponse
	if err := json.Unmarshal(init.Body.Bytes(), &transfer); err != nil || init.Code != 200 {
		t.Fatalf("init=%s err=%v", init.Body, err)
	}
	chunk := request("PUT", "/?offset=0", []byte("123"), transfer.TransferID, s.UploadChunk)
	completion := request("POST", "/", nil, transfer.TransferID, s.CompleteUpload)
	tr, ok, err := getTransfer(db, transfer.TransferID)
	if err != nil || !ok || tr.State != TransferUploading || tr.TransferredSize != 0 {
		t.Fatalf("unexpected progress after remote close failure: %+v, %v", tr, err)
	}
	if failing.count.Load() != 1 || chunk.Code != http.StatusBadGateway || completion.Code != http.StatusBadRequest {
		t.Fatalf("close failures=%d, chunk=%d %s, completion=%d %s", failing.count.Load(), chunk.Code, chunk.Body, completion.Code, completion.Body)
	}
}
