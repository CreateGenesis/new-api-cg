package relay

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/gin-gonic/gin"
)

const (
	mshResponseMemoryLimit = 256 << 10
	mshResponseLimit       = 128 << 20
)

// mshResponseWriter holds the response until the upstream has supplied its cache usage.
type mshResponseWriter struct {
	gin.ResponseWriter
	header          http.Header
	status          int
	responseStarted bool
	flushRequested  bool
	closed          bool
	size            int64
	limit           int64
	memory          bytes.Buffer
	file            *os.File
	err             error
}

func newMshResponseWriter(writer gin.ResponseWriter) *mshResponseWriter {
	return &mshResponseWriter{
		ResponseWriter: writer,
		header:         writer.Header().Clone(),
		status:         writer.Status(),
		limit:          mshResponseLimit,
	}
}

func (w *mshResponseWriter) Header() http.Header {
	return w.header
}

func (w *mshResponseWriter) Status() int {
	return w.status
}

func (w *mshResponseWriter) WriteHeader(status int) {
	if !w.responseStarted && status > 0 {
		w.status = status
	}
}

func (w *mshResponseWriter) WriteHeaderNow() {
	w.responseStarted = true
}

func (w *mshResponseWriter) Flush() {
	w.WriteHeaderNow()
	w.flushRequested = true
}

func (w *mshResponseWriter) WriteString(value string) (int, error) {
	return w.Write([]byte(value))
}

func (w *mshResponseWriter) Write(data []byte) (int, error) {
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.err != nil {
		return 0, w.err
	}
	if int64(len(data)) > w.limit-w.size {
		w.err = fmt.Errorf("buffered Msh response exceeds %d bytes", w.limit)
		return 0, w.err
	}
	w.WriteHeaderNow()
	if w.file == nil && w.size+int64(len(data)) <= mshResponseMemoryLimit {
		n, err := w.memory.Write(data)
		w.size += int64(n)
		return n, err
	}
	if w.file == nil {
		w.file, w.err = os.CreateTemp("", "new-api-msh-response-*")
		if w.err != nil {
			return 0, w.err
		}
		if _, w.err = w.memory.WriteTo(w.file); w.err != nil {
			return 0, w.err
		}
		w.memory = bytes.Buffer{}
	}
	n, err := w.file.Write(data)
	w.size += int64(n)
	if n != len(data) && err == nil {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}

func (w *mshResponseWriter) flushResponse() error {
	if w.closed {
		return os.ErrClosed
	}
	if w.err != nil {
		return w.err
	}
	if w.Written() {
		return fmt.Errorf("downstream response already committed before Msh replay")
	}
	var body io.Reader = bytes.NewReader(w.memory.Bytes())
	if w.file != nil {
		if _, err := w.file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		body = w.file
	}

	var budget helper.StreamWriteBudget
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(budget.Deadline(time.Now(), int(w.size)))
	downstream := w.ResponseWriter.Header()
	clear(downstream)
	maps.Copy(downstream, w.header)
	w.ResponseWriter.WriteHeader(w.status)
	if w.size == 0 {
		w.ResponseWriter.WriteHeaderNow()
	} else {
		n, err := io.Copy(w.ResponseWriter, body)
		if err != nil {
			return err
		}
		if n != w.size {
			return io.ErrUnexpectedEOF
		}
	}
	if w.flushRequested {
		w.ResponseWriter.Flush()
	}
	return nil
}

func (w *mshResponseWriter) close() {
	w.closed = true
	w.memory = bytes.Buffer{}
	if w.file != nil {
		_ = w.file.Close()
		if err := os.Remove(w.file.Name()); err != nil && !os.IsNotExist(err) {
			common.SysError("failed to remove Msh response buffer: " + err.Error())
		}
		w.file = nil
	}
}
