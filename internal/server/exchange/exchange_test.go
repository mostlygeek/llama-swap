package exchange

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ swaputil.StatusMarker = (*Writer)(nil)

type recordingTap struct {
	statuses []int
	types    []string
	data     string
	onData   func()
}

func (t *recordingTap) Header(status int, h http.Header) {
	t.statuses = append(t.statuses, status)
	t.types = append(t.types, h.Get("Content-Type"))
}

func (t *recordingTap) Data(p []byte) {
	t.data += string(p)
	if t.onData != nil {
		t.onData()
	}
}

func TestExchange_TapsSeeTheResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	w := Wrap(rec)
	var clientHad []string
	first := &recordingTap{onData: func() { clientHad = append(clientHad, rec.Body.String()) }}
	second := &recordingTap{}
	w.Attach(first)
	w.Attach(second)

	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusCreated)
	w.WriteHeader(http.StatusInternalServerError) // ignored, already sent
	_, _ = io.WriteString(w, "one ")
	_, _ = io.WriteString(w, "two")

	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "one two", rec.Body.String())
	assert.Equal(t, http.StatusCreated, w.Status())
	for _, tap := range []*recordingTap{first, second} {
		assert.Equal(t, []int{http.StatusCreated}, tap.statuses)
		assert.Equal(t, []string{"text/plain"}, tap.types)
		assert.Equal(t, "one two", tap.data)
	}
	assert.Equal(t, []string{"one ", "one two"}, clientHad, "the client is served first")
}

func TestExchange_WrapReusesWriter(t *testing.T) {
	w := Wrap(httptest.NewRecorder())
	assert.Same(t, w, Wrap(w))
}

func TestExchange_ImplicitStatus(t *testing.T) {
	for name, start := range map[string]func(*Writer){
		"write": func(w *Writer) { _, _ = w.Write([]byte("x")) },
		"flush": func(w *Writer) { w.Flush() },
	} {
		t.Run(name, func(t *testing.T) {
			w := Wrap(httptest.NewRecorder())
			tap := &recordingTap{}
			w.Attach(tap)
			assert.False(t, w.WroteHeader())
			start(w)
			assert.True(t, w.WroteHeader())
			assert.Equal(t, http.StatusOK, w.Status())
			assert.Equal(t, []int{http.StatusOK}, tap.statuses)
		})
	}
}

func TestExchange_InformationalStatusIsNotFinal(t *testing.T) {
	w := Wrap(httptest.NewRecorder())
	tap := &recordingTap{}
	w.Attach(tap)
	w.WriteHeader(http.StatusContinue)
	assert.False(t, w.WroteHeader())
	assert.Empty(t, tap.statuses)
	w.WriteHeader(http.StatusInternalServerError)
	assert.Equal(t, http.StatusInternalServerError, w.Status())
	assert.Equal(t, []int{http.StatusInternalServerError}, tap.statuses)
}

type markRecorder struct {
	*httptest.ResponseRecorder
	marked int
}

func (m *markRecorder) MarkStatus(code int) { m.marked = code }
func (m *markRecorder) WroteHeader() bool   { return false }

func TestExchange_MarkStatusForwards(t *testing.T) {
	rec := &markRecorder{ResponseRecorder: httptest.NewRecorder()}
	w := Wrap(rec)
	w.MarkStatus(swaputil.StatusClientClosedRequest)
	assert.Equal(t, swaputil.StatusClientClosedRequest, w.Status())
	assert.Equal(t, swaputil.StatusClientClosedRequest, rec.marked)
	assert.False(t, w.WroteHeader())
}

// shortWriter accepts limit bytes and then fails, like a client hanging up.
type shortWriter struct {
	*httptest.ResponseRecorder
	limit int
}

func (w *shortWriter) Write(p []byte) (int, error) {
	n := min(w.limit, len(p))
	w.limit -= n
	if n < len(p) {
		return n, errors.New("client gone")
	}
	return n, nil
}

func TestExchange_TapsSeeOnlyWhatWasSent(t *testing.T) {
	w := Wrap(&shortWriter{httptest.NewRecorder(), 3})
	tap := &recordingTap{}
	w.Attach(tap)
	n, err := w.Write([]byte("abcdef"))
	assert.Equal(t, 3, n)
	assert.Error(t, err)
	assert.Equal(t, "abc", tap.data)
}

func TestExchange_UpgradeIsNotABody(t *testing.T) {
	rec := httptest.NewRecorder()
	w := Wrap(rec)
	tap := &recordingTap{}
	w.Attach(tap)
	w.WriteHeader(http.StatusSwitchingProtocols)
	_, _ = w.Write([]byte("websocket frame bytes"))
	assert.Empty(t, tap.data)
	assert.Equal(t, "websocket frame bytes", rec.Body.String())
}

type hijackRecorder struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

type recordingConnTap struct{ client, server string }

func (t *recordingConnTap) ClientData(p []byte) { t.client += string(p) }
func (t *recordingConnTap) ServerData(p []byte) { t.server += string(p) }

func TestExchange_Hijack(t *testing.T) {
	t.Run("returns the connection itself without taps", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		w := Wrap(&hijackRecorder{httptest.NewRecorder(), server})
		conn, _, err := w.Hijack()
		require.NoError(t, err)
		assert.True(t, conn == server)
		assert.Equal(t, http.StatusSwitchingProtocols, w.Status())
		assert.True(t, w.WroteHeader())
	})

	t.Run("shows both directions to taps", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		w := Wrap(&hijackRecorder{httptest.NewRecorder(), server})
		tap := &recordingConnTap{}
		w.AttachConn(tap)
		conn, _, err := w.Hijack()
		require.NoError(t, err)

		go func() {
			_, _ = client.Write([]byte("ping"))
			_, _ = io.ReadFull(client, make([]byte, 4))
		}()
		_, err = io.ReadFull(conn, make([]byte, 4))
		require.NoError(t, err)
		_, err = conn.Write([]byte("pong"))
		require.NoError(t, err)
		assert.Equal(t, "ping", tap.client)
		assert.Equal(t, "pong", tap.server)
	})

	t.Run("fails when the underlying writer cannot", func(t *testing.T) {
		w := Wrap(httptest.NewRecorder())
		_, _, err := w.Hijack()
		assert.Error(t, err)
		assert.Equal(t, http.StatusOK, w.Status())
	})
}
