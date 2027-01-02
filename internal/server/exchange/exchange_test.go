package exchange

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ swaputil.StatusMarker = (*Writer)(nil)

type recordingObserver struct {
	statuses []int
	types    []string
	data     string
	onData   func()
}

func (o *recordingObserver) Header(status int, h http.Header) {
	o.statuses = append(o.statuses, status)
	o.types = append(o.types, h.Get("Content-Type"))
}

func (o *recordingObserver) Data(p []byte) {
	o.data += string(p)
	if o.onData != nil {
		o.onData()
	}
}

func TestExchange_TapsSeeTheResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	w := Wrap(rec)
	var clientHad []string
	first := &recordingObserver{onData: func() { clientHad = append(clientHad, rec.Body.String()) }}
	second := &recordingObserver{}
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
	for _, obs := range []*recordingObserver{first, second} {
		assert.Equal(t, []int{http.StatusCreated}, obs.statuses)
		assert.Equal(t, []string{"text/plain"}, obs.types)
		assert.Equal(t, "one two", obs.data)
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
			obs := &recordingObserver{}
			w.Attach(obs)
			assert.False(t, w.WroteHeader())
			start(w)
			assert.True(t, w.WroteHeader())
			assert.Equal(t, http.StatusOK, w.Status())
			assert.Equal(t, []int{http.StatusOK}, obs.statuses)
		})
	}
}

func TestExchange_InformationalStatusIsNotFinal(t *testing.T) {
	w := Wrap(httptest.NewRecorder())
	obs := &recordingObserver{}
	w.Attach(obs)
	w.WriteHeader(http.StatusContinue)
	assert.False(t, w.WroteHeader())
	assert.Empty(t, obs.statuses)
	w.WriteHeader(http.StatusInternalServerError)
	assert.Equal(t, http.StatusInternalServerError, w.Status())
	assert.Equal(t, []int{http.StatusInternalServerError}, obs.statuses)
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
	obs := &recordingObserver{}
	w.Attach(obs)
	n, err := w.Write([]byte("abcdef"))
	assert.Equal(t, 3, n)
	assert.Error(t, err)
	assert.Equal(t, "abc", obs.data)
}

func TestExchange_UpgradeIsNotABody(t *testing.T) {
	rec := httptest.NewRecorder()
	w := Wrap(rec)
	obs := &recordingObserver{}
	w.Attach(obs)
	w.WriteHeader(http.StatusSwitchingProtocols)
	_, _ = w.Write([]byte("websocket frame bytes"))
	assert.Empty(t, obs.data)
	assert.Equal(t, "websocket frame bytes", rec.Body.String())
}

type hijackRecorder struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

type recordingConnObserver struct{ client, server string }

func (o *recordingConnObserver) ClientData(p []byte) { o.client += string(p) }
func (o *recordingConnObserver) ServerData(p []byte) { o.server += string(p) }

func TestExchange_Hijack(t *testing.T) {
	t.Run("returns the connection itself without observers", func(t *testing.T) {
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

	t.Run("shows both directions to observers", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		w := Wrap(&hijackRecorder{httptest.NewRecorder(), server})
		obs := &recordingConnObserver{}
		w.AttachConn(obs)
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
		assert.Equal(t, "ping", obs.client)
		assert.Equal(t, "pong", obs.server)
	})

	t.Run("fails when the underlying writer cannot", func(t *testing.T) {
		w := Wrap(httptest.NewRecorder())
		_, _, err := w.Hijack()
		assert.Error(t, err)
		assert.Equal(t, http.StatusOK, w.Status())
	})
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.deadline = t
	return nil
}

func TestExchange_WriteDeadline(t *testing.T) {
	dst := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	w := Wrap(dst)
	deadline := time.Now().Add(time.Second)
	require.NoError(t, http.NewResponseController(w).SetWriteDeadline(deadline))
	assert.Equal(t, deadline, dst.deadline)
	err := http.NewResponseController(Wrap(httptest.NewRecorder())).SetWriteDeadline(deadline)
	assert.ErrorIs(t, err, http.ErrNotSupported)
}
