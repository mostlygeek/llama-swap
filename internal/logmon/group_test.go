package logmon

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestGroup_RoutesSelectedStreamsToStdout(t *testing.T) {
	var stdout bytes.Buffer
	g := NewGroup(&stdout, true, false, true)

	g.ProxyLogs.Info("PROXYLINE")
	g.UpstreamLogs.Info("UPSTREAMLINE")
	g.HttpLogs.Info("HTTPLINE")

	for name, got := range map[string]string{
		"stdout": stdout.String(),
		"mux":    string(g.MuxLogs.GetHistory()),
	} {
		if !strings.Contains(got, "PROXYLINE") || !strings.Contains(got, "HTTPLINE") {
			t.Errorf("%s missing proxy or http line: %q", name, got)
		}
		if strings.Contains(got, "UPSTREAMLINE") {
			t.Errorf("%s should not contain upstream line: %q", name, got)
		}
	}

	// Every stream keeps its own history, whether it reaches stdout or not.
	if h := string(g.UpstreamLogs.GetHistory()); !strings.Contains(h, "UPSTREAMLINE") {
		t.Errorf("upstream history = %q", h)
	}
	if h := string(g.ProxyLogs.GetHistory()); strings.Contains(h, "HTTPLINE") {
		t.Errorf("proxy history should not contain http line: %q", h)
	}
}

func TestGroup_NoStreamsDiscardsStdout(t *testing.T) {
	var stdout bytes.Buffer
	g := NewGroup(&stdout, false, false, false)

	g.ProxyLogs.Info("PROXYLINE")
	g.UpstreamLogs.Info("UPSTREAMLINE")
	g.HttpLogs.Info("HTTPLINE")

	if stdout.Len() != 0 {
		t.Errorf("stdout should be empty, got %q", stdout.String())
	}
	if h := g.MuxLogs.GetHistory(); len(h) != 0 {
		t.Errorf("mux history should be empty, got %q", h)
	}
}

func TestGroup_Stream(t *testing.T) {
	g := NewGroup(&bytes.Buffer{}, true, true, true)
	for id, want := range map[StreamID]*Monitor{
		StreamProxy:    g.ProxyLogs,
		StreamUpstream: g.UpstreamLogs,
		StreamHTTP:     g.HttpLogs,
	} {
		if got, ok := g.Stream(id); !ok || got != want {
			t.Errorf("Stream(%q) = %p, %v; want %p", id, got, ok, want)
		}
	}
	if _, ok := g.Stream("mux"); ok {
		t.Error("Stream(\"mux\") should not resolve")
	}
}

func TestGroup_SetLogLevel(t *testing.T) {
	g := NewGroup(&bytes.Buffer{}, true, true, true)
	g.SetLogLevel(LevelWarn)

	for _, m := range []*Monitor{g.ProxyLogs, g.UpstreamLogs, g.HttpLogs} {
		m.Info("hidden")
		m.Warn("shown")
		h := string(m.GetHistory())
		if strings.Contains(h, "hidden") || !strings.Contains(h, "shown") {
			t.Errorf("history = %q", h)
		}
	}
}

type recoveringOutput struct {
	bytes.Buffer
	failed bool
}

func (w *recoveringOutput) Write(p []byte) (int, error) {
	if !w.failed {
		w.failed = true
		n, _ := w.Buffer.Write(p[:1])
		return n, io.ErrShortWrite
	}
	return w.Buffer.Write(p)
}

func TestGroup_StdoutFailureKeepsDraining(t *testing.T) {
	out := &recoveringOutput{}
	g := NewGroup(out, false, true, false)
	defer g.MuxLogs.Close()
	defer g.HttpLogs.Close()
	defer g.ProxyLogs.Close()
	defer g.UpstreamLogs.Close()

	for _, line := range []string{"first\n", "second\n"} {
		if n, err := g.UpstreamLogs.Write([]byte(line)); err != nil || n != len(line) {
			t.Fatalf("upstream write = %d, %v", n, err)
		}
	}
	if got := out.String(); got != "fsecond\n" {
		t.Errorf("stdout = %q, want later writes to resume without repeating bytes", got)
	}
	for _, m := range []*Monitor{g.UpstreamLogs, g.MuxLogs} {
		if got := string(m.GetHistory()); got != "first\nsecond\n" {
			t.Errorf("history = %q", got)
		}
	}
}

func TestGroup_PausedStdout(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	defer reader.Close()
	g := NewGroup(writer, true, true, false)
	defer g.MuxLogs.Close()
	defer g.ProxyLogs.Close()
	defer g.UpstreamLogs.Close()
	defer g.HttpLogs.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		chunk := bytes.Repeat([]byte("x"), 32<<10)
		for range 128 {
			g.UpstreamLogs.Write(chunk)
		}
		g.ProxyLogs.Write([]byte("finished"))
	}()
	select {
	case <-done:
		if !bytes.HasSuffix(g.MuxLogs.GetHistory(), []byte("finished")) {
			t.Fatal("combined history missed the last log line")
		}
	case <-time.After(time.Second):
		reader.Close()
		<-done
		t.Fatal("paused stdout held up log writers")
	}
}

func TestGroup_PipeRecovery(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	m := &pipeMirror{out: writer, pending: newCircularBuffer(8)}
	g := &Group{pipe: m}
	m.Write([]byte("first"))
	var buf [1]byte
	if _, err := io.ReadFull(reader, buf[:]); err != nil {
		t.Fatal(err)
	}
	// The drain cannot finish "first" until we read the rest.
	p := []byte("0123456789")
	m.Write(p)
	copy(p, "xxxxxxxxxx")
	m.Write([]byte("AB"))
	g.FlushStdout(time.Millisecond)
	got := make(chan string, 1)
	go func() {
		out, _ := io.ReadAll(reader)
		got <- string(buf[:]) + string(out)
	}()
	g.FlushStdout(time.Second)
	m.Write([]byte("again"))
	g.FlushStdout(time.Second)
	writer.Close()
	if s := <-got; s != "first\n[WARN] slow stdout pipe dropped 4 log bytes\n456789ABagain" {
		t.Fatalf("pipe output = %q", s)
	}
}
