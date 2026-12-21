package modelmanager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

func TestModelManager_InspectionBounds(t *testing.T) {
	data := fixtureModel(t)
	if _, err := parseGGUFHeader(bytes.NewReader(data), 1); err == nil {
		t.Fatal("short file accepted")
	}
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint32(7))
	_ = binary.Write(&buf, binary.LittleEndian, uint64(maxLayers+1))
	if _, err := readGGUFValue(&buf, 9, "test.attention.recurrent_layers"); err == nil || !strings.Contains(err.Error(), "layers") {
		t.Fatalf("unbounded layer array: %v", err)
	}
	for _, key := range []string{"block_count", "attention.head_count", "attention.key_length", "ssm.state_size", "nextn_predict_layers"} {
		h := &ggufHeader{Arch: "test", Meta: map[string]any{"test." + key: uint64(1 << 32)}}
		if _, err := estimate([]*ggufHeader{h}, 0, 8192, "f16", 0, 0, "llama-server"); err == nil {
			t.Fatalf("unbounded %s", key)
		}
	}
	h := &ggufHeader{Arch: "test", Meta: map[string]any{"test.block_count": int64(4), "test.attention.head_count": int64(2), "test.embedding_length": int64(16), "test.attention.sliding_window_pattern": int64(2), "test.attention.sliding_window": int64(512)}, Tensors: []ggufTensor{{Name: "token_embd.weight", Size: 100}}}
	e, err := estimate([]*ggufHeader{h}, 0, 4096, "f16", 0, 0, "llama-server --device none -ngl all")
	if err != nil || e.VRAMGiB != 0 || e.KVBytesToken != 128 || e.WeightsGiB*gib != 100 {
		t.Fatalf("CPU placement %+v %v", e, err)
	}
}

func TestTaskQueue_PersistsInterruptedDownloadWithoutSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.json")
	q := newTaskQueueAt(path, nil)
	q.mu.Lock()
	q.next = 4
	task := &Task{ID: "4", Kind: "download", Title: "org/model", State: TaskRunning, BytesDone: 17, BytesTotal: 100, ReservedBytes: 83, DiskPath: "/models", Resume: &DownloadResume{Repo: "org/model", SHA: "abc", Dir: "ssd", Files: []DownloadPart{{File: "x.gguf", Dest: "/models/x.gguf", URL: "https://huggingface.co/org/model/resolve/abc/x.gguf", Size: 100}}}}
	q.tasks[task.ID] = task
	q.order = []string{task.ID}
	q.persistLocked()
	q.mu.Unlock()
	if err := q.flushPersist(); err != nil {
		t.Fatal(err)
	}
	q.closePersistence()

	restored := newTaskQueueAt(path, nil)
	defer restored.closePersistence()
	got := restored.list()
	if len(got) != 1 || got[0].State != TaskInterrupted || got[0].BytesDone != 17 || got[0].Resume == nil || got[0].Resume.SHA != "abc" {
		t.Fatalf("restored task = %+v", got)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "Authorization") || strings.Contains(string(b), "secret-token") {
		t.Fatalf("persisted task contains credentials: %s", b)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("task file mode=%v err=%v", info.Mode().Perm(), err)
	}
}

func TestTaskQueue_ReservationStates(t *testing.T) {
	for _, state := range []TaskState{TaskQueued, TaskRunning, TaskPaused, TaskInterrupted} {
		if !reservesDiskSpace(Task{State: state, ReservedBytes: 60}) {
			t.Errorf("%s must reserve disk", state)
		}
	}
	for _, state := range []TaskState{TaskCancelled, TaskFailed, TaskDone} {
		if reservesDiskSpace(Task{State: state, ReservedBytes: 60}) {
			t.Errorf("%s must release disk", state)
		}
	}
}

func TestDownloadReuseRequiresMatchingSizeAndChecksum(t *testing.T) {
	cold, target := t.TempDir(), t.TempDir()
	file := "model.gguf"
	coldDir := config.ModelManagerDir{ID: "cold", Path: cold}
	source, err := targetPath(coldDir, "org/model", file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(source), 0755); err != nil {
		t.Fatal(err)
	}
	data := []byte("verified model bytes")
	if err := os.WriteFile(source, data, 0600); err != nil {
		t.Fatal(err)
	}
	mm := config.ModelManagerConfig{Dirs: []config.ModelManagerDir{{ID: "ssd", Path: target}, coldDir}}
	if got, err := reusableSource(context.Background(), mm, "ssd", "org/model", file, int64(len(data)), sha(data), nil); err != nil || got != source {
		t.Fatalf("matching file not reused: %q", got)
	}
	if got, err := reusableSource(context.Background(), mm, "ssd", "org/model", file, int64(len(data)+1), sha(data), nil); err != nil || got != "" {
		t.Fatalf("wrong-sized file reused: %q", got)
	}
	if got, err := reusableSource(context.Background(), mm, "ssd", "org/model", file, int64(len(data)), strings.Repeat("0", 64), nil); err != nil || got != "" {
		t.Fatalf("wrong-checksum file reused: %q", got)
	}
}

func TestDownloadRunKeepsCompletePartAndFetchesMissingPart(t *testing.T) {
	first, second := []byte("already complete"), []byte("download the rest")
	sum := func(data []byte) string { h := sha256.Sum256(data); return hex.EncodeToString(h[:]) }
	root := t.TempDir()
	firstPath := filepath.Join(root, "org", "repo", "first.gguf")
	if err := os.MkdirAll(filepath.Dir(firstPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(firstPath, first, 0600); err != nil {
		t.Fatal(err)
	}
	requests := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		if r.URL.Path != "/second" {
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(second)
	}))
	defer srv.Close()
	m := New("", "", nil)
	defer m.queue.closePersistence()
	m.hf = &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	dir := config.ModelManagerDir{ID: "ssd", Label: "SSD", Path: root}
	cfg := config.Config{}
	cfg.ModelManager.Dirs = []config.ModelManagerDir{dir}
	m.Attach(cfg, &fakeRuntime{})
	resume := &DownloadResume{Repo: "org/repo", Files: []DownloadPart{
		{File: "first.gguf", Dest: firstPath, URL: srv.URL + "/first", Size: int64(len(first)), SHA256: sum(first)},
		{File: "second.gguf", Dest: filepath.Join(root, "org", "repo", "second.gguf"), URL: srv.URL + "/second", Size: int64(len(second)), SHA256: sum(second)},
	}}
	_, err := m.runDownload(context.Background(), &Task{ID: "1", Kind: "download", State: TaskRunning, Resume: resume}, dir, resume, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || requests[0] != "/second" {
		t.Fatalf("requests=%v", requests)
	}
	for path, want := range map[string][]byte{firstPath: first, filepath.Join(root, "org", "repo", "second.gguf"): second} {
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: %q err=%v", path, got, err)
		}
	}
}

func TestDownloadRunInterruptionKeepsResumablePartUnregistered(t *testing.T) {
	payload := bytes.Repeat([]byte("model-data"), 100)
	sum := sha256.Sum256(payload)
	started := make(chan struct{})
	var firstRequest atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var offset int
		if r.Header.Get("Range") != "" {
			_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &offset)
		}
		if offset == 0 && firstRequest.CompareAndSwap(false, true) {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			_, _ = w.Write(payload[:200])
			w.(http.Flusher).Flush()
			close(started)
			<-r.Context().Done()
			return
		}
		if offset <= 0 || offset >= len(payload) {
			http.Error(w, "invalid resume range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(payload)-1, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)-offset))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[offset:])
	}))
	defer server.Close()

	root := t.TempDir()
	dest := filepath.Join(root, "org", "repo", "model.gguf")
	dir := config.ModelManagerDir{ID: "ssd", Path: root}
	cfg := config.Config{}
	cfg.ModelManager.Dirs = []config.ModelManagerDir{dir}
	m := New("", "", nil)
	t.Cleanup(m.queue.closePersistence)
	m.hf = &hfClient{base: server.URL, token: func() string { return "" }, http: server.Client()}
	m.Attach(cfg, &fakeRuntime{})
	resume := &DownloadResume{Repo: "org/repo", Dir: "ssd", Files: []DownloadPart{{
		File: "model.gguf", Dest: dest, URL: server.URL + "/model.gguf", Size: int64(len(payload)), SHA256: hex.EncodeToString(sum[:]),
	}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := m.runDownload(ctx, &Task{ID: "interrupted", Kind: "download", State: TaskRunning, Resume: resume}, dir, resume, "test")
		done <- err
	}()
	<-started
	part := partialPath(dest, resume.Files[0].URL)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if info, err := os.Stat(part); err == nil && info.Size() > 0 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatal("download did not persist partial bytes before cancellation")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("interrupted download succeeded")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("partial model was installed at final path: %v", err)
	}
	if info, err := os.Stat(part); err != nil || info.Size() == 0 {
		t.Fatalf("resumable partial missing: info=%v err=%v", info, err)
	}
	if _, err := m.runDownload(context.Background(), &Task{ID: "resumed", Kind: "download", State: TaskRunning, Resume: resume}, dir, resume, "test"); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("resumed file differs: %v", err)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatalf("completed download left a partial file: %v", err)
	}
	current, _ := m.state()
	if len(current.Models) != 0 {
		t.Fatalf("interrupted model was registered: %+v", current.Models)
	}
}

func TestInterruptedMoveCleanupKeepsOriginalAndRemovesRecordedPart(t *testing.T) {
	root, target := t.TempDir(), t.TempDir()
	source := filepath.Join(root, "model.gguf")
	if err := os.WriteFile(source, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "model.gguf.part"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	m := New("", "", nil)
	m.queue.mu.Lock()
	m.queue.tasks["9"] = &Task{ID: "9", Kind: "move", State: TaskInterrupted, MoveTargetDir: "ssd", MoveSourceDir: "hdd", MovePath: source, MovePartPaths: []string{"model.gguf.part"}}
	m.queue.order = []string{"9"}
	m.queue.mu.Unlock()
	cfg := config.Config{}
	cfg.ModelManager.Dirs = []config.ModelManagerDir{{ID: "ssd", Path: target}, {ID: "hdd", Path: root}}
	m.Attach(cfg, &fakeRuntime{})
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("original removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "model.gguf.part")); !os.IsNotExist(err) {
		t.Fatalf("partial remains: %v", err)
	}
	if got := m.queue.list()[0]; !strings.Contains(got.Error, "retry is available") {
		t.Fatalf("task status: %+v", got)
	}
}

func TestInterruptedMoveCleanupKeepsDestinationWhenConfigUsesIt(t *testing.T) {
	for _, phase := range []string{"copying", "switching", "removing-source"} {
		for _, parts := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s_%d_parts", phase, parts), func(t *testing.T) {
				sourceDir, targetDir := t.TempDir(), t.TempDir()
				modelsDir := filepath.Join(targetDir, "weights")
				if err := os.Mkdir(modelsDir, 0700); err != nil {
					t.Fatal(err)
				}
				sourceName := "model.gguf"
				if parts == 2 {
					sourceName = "model-00001-of-00002.gguf"
				}
				source := filepath.Join(sourceDir, sourceName)
				data := []byte("complete original")
				if err := os.WriteFile(source, data, 0600); err != nil {
					t.Fatal(err)
				}
				if parts == 2 {
					if err := os.WriteFile(filepath.Join(sourceDir, "model-00002-of-00002.gguf"), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				installed := make([]string, parts)
				for i := range installed {
					installed[i] = filepath.Join("weights", fmt.Sprintf("moved-%d.gguf", i))
					if err := os.WriteFile(filepath.Join(targetDir, installed[i]), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				vaePath := filepath.Join(targetDir, "vae.bin")
				if err := os.WriteFile(vaePath, data, 0600); err != nil {
					t.Fatal(err)
				}
				m := New("", "", nil)
				defer m.queue.closePersistence()
				m.queue.mu.Lock()
				m.queue.tasks["9"] = &Task{ID: "9", Kind: "move", State: TaskInterrupted, MovePhase: phase, MoveTargetDir: "ssd", MoveSourceDir: "hdd", MovePath: source, MovePartPaths: []string{"moved-0.gguf.part"}, MoveInstalledPaths: installed}
				m.queue.order = []string{"9"}
				m.queue.mu.Unlock()
				cfg := config.Config{}
				cfg.ModelManager.Dirs = []config.ModelManagerDir{{ID: "ssd", Path: targetDir}, {ID: "hdd", Path: sourceDir}}
				cfg.Models = map[string]config.ModelConfig{"model": {Cmd: "server --model " + filepath.Join(targetDir, installed[0]) + " --models " + modelsDir + " --vae " + vaePath}}
				m.Attach(cfg, &fakeRuntime{})
				if _, err := os.Stat(filepath.Join(targetDir, installed[0])); err != nil {
					t.Fatalf("registered destination deleted: %v", err)
				}
				task, _ := m.queue.get("9")
				if !task.MoveFinishAvailable {
					t.Fatalf("finish move unavailable: %+v", task)
				}
				if err := m.finishInterruptedMove("9", "test"); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(time.Second)
				for time.Now().Before(deadline) {
					finished, _ := m.queue.get("9")
					if finished.State == TaskDone {
						break
					}
					time.Sleep(time.Millisecond)
				}
				finished, _ := m.queue.get("9")
				if finished.State != TaskDone {
					t.Fatalf("finish task: %+v", finished)
				}
				if _, err := os.Stat(source); !os.IsNotExist(err) {
					t.Fatalf("source remains after finish: %v", err)
				}
				if _, err := os.Stat(filepath.Join(targetDir, installed[0])); err != nil {
					t.Fatalf("destination missing: %v", err)
				}
				if _, err := os.Stat(vaePath); err != nil {
					t.Fatalf("VAE destination missing: %v", err)
				}
			})
		}
	}
}

func TestInterruptedMoveCleanupDropsUnreferencedCopiesAcrossPhases(t *testing.T) {
	for _, phase := range []string{"copying", "switching"} {
		t.Run(phase, func(t *testing.T) {
			sourceDir, targetDir := t.TempDir(), t.TempDir()
			source := filepath.Join(sourceDir, "model.gguf")
			data := []byte("complete original")
			if err := os.WriteFile(source, data, 0600); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(targetDir, "model.gguf")
			if err := os.WriteFile(dest, data, 0600); err != nil {
				t.Fatal(err)
			}
			m := New("", "", nil)
			defer m.queue.closePersistence()
			m.queue.mu.Lock()
			m.queue.tasks["10"] = &Task{ID: "10", Kind: "move", State: TaskInterrupted, MovePhase: phase, MoveTargetDir: "ssd", MoveSourceDir: "hdd", MovePath: source, MovePartPaths: []string{"model.gguf.part"}, MoveInstalledPaths: []string{"model.gguf"}}
			m.queue.order = []string{"10"}
			m.queue.mu.Unlock()
			cfg := config.Config{}
			cfg.ModelManager.Dirs = []config.ModelManagerDir{{ID: "ssd", Path: targetDir}, {ID: "hdd", Path: sourceDir}}
			cfg.Models = map[string]config.ModelConfig{"model": {Cmd: "server --model " + source}}
			m.Attach(cfg, &fakeRuntime{})
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatalf("unreferenced copy remains: %v", err)
			}
			if _, err := os.Stat(source); err != nil {
				t.Fatalf("source removed: %v", err)
			}
		})
	}
}

func TestRetryNormalGGUFMoveUsesRetryEndpoint(t *testing.T) {
	sourceDir, targetDir := t.TempDir(), t.TempDir()
	source := filepath.Join(sourceDir, "model.gguf")
	if err := os.WriteFile(source, []byte("weights"), 0600); err != nil {
		t.Fatal(err)
	}
	m := New("", "", nil)
	defer m.queue.closePersistence()
	cfg := config.Config{}
	cfg.ModelManager.Enabled = true
	cfg.ModelManager.APIKeys = []string{"secret"}
	cfg.ModelManager.Dirs = []config.ModelManagerDir{{ID: "source", Path: sourceDir}, {ID: "target", Path: targetDir}}
	m.queue.mu.Lock()
	m.queue.tasks["retry-normal"] = &Task{ID: "retry-normal", Kind: "move", State: TaskInterrupted, MoveSourceDir: "source", MoveTargetDir: "target", MovePath: source, MoveSourcePaths: []string{"model.gguf"}}
	m.queue.order = []string{"retry-normal"}
	m.queue.mu.Unlock()
	m.Attach(cfg, &fakeRuntime{})

	w := call(m, http.MethodPost, "/api/manager/tasks/retry-normal/retry", "secret", struct{}{}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("retry endpoint: %d %s", w.Code, w.Body)
	}
	var task Task
	if err := json.Unmarshal(w.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, current := range m.queue.list() {
			if current.ID == task.ID {
				task = current
			}
		}
		if task.State == TaskDone || task.State == TaskFailed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if task.State != TaskDone {
		t.Fatalf("retry task ended %s: %s", task.State, task.Error)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "model.gguf")); err != nil {
		t.Fatalf("retried move did not install GGUF: %v", err)
	}
}

func TestDownloadRetryHasGlobalTwentyAttemptLimit(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 100)
	sum := sha256.Sum256(data)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(data))) // every response ends before the advertised body
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data[:10])
	}))
	defer srv.Close()
	client := &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	err := downloadFile(context.Background(), client, srv.URL, filepath.Join(t.TempDir(), "m.gguf"), int64(len(data)), hex.EncodeToString(sum[:]), func(int64) {})
	if err == nil || calls.Load() != 20 {
		t.Fatalf("err=%v calls=%d, want 20", err, calls.Load())
	}
}

func TestDownloadRunAllowsTwentyFiveSuccessfulParts(t *testing.T) {
	root := t.TempDir()
	data := []byte("x")
	sum := sha256.Sum256(data)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
	defer srv.Close()
	dir := config.ModelManagerDir{ID: "ssd", Label: "SSD", Path: root}
	m := New("", "", nil)
	defer m.queue.closePersistence()
	m.hf = &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	cfg := config.Config{}
	cfg.ModelManager.Dirs = []config.ModelManagerDir{dir}
	m.Attach(cfg, &fakeRuntime{})
	resume := &DownloadResume{Repo: "org/repo", Dir: "ssd"}
	for i := 0; i < 25; i++ {
		file := fmt.Sprintf("part-%02d.bin", i)
		dest, err := targetPath(dir, resume.Repo, file)
		if err != nil {
			t.Fatal(err)
		}
		resume.Files = append(resume.Files, DownloadPart{File: file, Dest: dest, URL: fmt.Sprintf("%s/%s", srv.URL, file), Size: 1, SHA256: hex.EncodeToString(sum[:])})
	}
	if _, err := m.runDownload(context.Background(), &Task{ID: "25", Kind: "download", State: TaskRunning, Resume: resume}, dir, resume, "test"); err != nil {
		t.Fatalf("25 successful parts failed: %v", err)
	}
}

func TestDownloadRetryDoesNotRetryPermanentHTTPFailure(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(http.StatusForbidden) }))
	defer srv.Close()
	client := &hfClient{http: srv.Client(), base: srv.URL, token: func() string { return "" }}
	err := downloadFile(context.Background(), client, srv.URL, filepath.Join(t.TempDir(), "model.gguf"), 4, "", func(int64) {})
	var status downloadHTTPError
	if !errors.As(err, &status) || status.Code != http.StatusForbidden || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestTaskQueue_FlushNeverDropsWaitersUnderSnapshotPressure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.json")
	q := newTaskQueueAt(path, nil)
	q.persistWriter = func(data []byte) error { time.Sleep(3 * time.Millisecond); return q.writeSnapshot(data) }
	defer q.closePersistence()
	q.mu.Lock()
	q.next = 1
	q.tasks["1"] = &Task{ID: "1", Kind: "download", State: TaskRunning, BytesTotal: 1000}
	q.order = []string{"1"}
	q.mu.Unlock()
	for round := 0; round < 20; round++ {
		q.updateID("1", func(t *Task) { t.BytesDone = int64(round * 50) })
		if round%3 == 0 {
			_ = q.flushPersist()
		}
	}
	q.updateID("1", func(t *Task) { t.BytesDone = 999 })
	done := make(chan error, 1)
	go func() { done <- q.flushPersist() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("flush waiter was dropped")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Tasks []Task `json:"tasks"`
	}
	if err = json.Unmarshal(b, &saved); err != nil || len(saved.Tasks) != 1 || saved.Tasks[0].BytesDone != 999 {
		t.Fatalf("final snapshot=%+v err=%v", saved, err)
	}
}

func TestTaskQueue_ClosePersistenceDrainsLatestSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.json")
	q := newTaskQueueAt(path, nil)
	started, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var writes atomic.Int32
	q.persistWriter = func(data []byte) error {
		if writes.Add(1) == 1 {
			close(started)
			<-release
		}
		return q.writeSnapshot(data)
	}
	q.mu.Lock()
	q.tasks["1"] = &Task{ID: "1", Kind: "download", State: TaskRunning}
	q.order, q.next = []string{"1"}, 1
	q.mu.Unlock()
	q.updateID("1", func(task *Task) { task.BytesDone = 1 })
	<-started
	q.updateID("1", func(task *Task) { task.BytesDone = 2 })
	go func() { q.closePersistence(); close(closed) }()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		q.mu.Lock()
		isClosed := q.persistClosed
		q.mu.Unlock()
		if isClosed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("persistence shutdown lost its final waiter")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Tasks []Task `json:"tasks"`
	}
	if err := json.Unmarshal(b, &saved); err != nil || len(saved.Tasks) != 1 || saved.Tasks[0].BytesDone != 2 {
		t.Fatalf("shutdown snapshot=%+v err=%v", saved, err)
	}
}

func TestOrphanPartsProtectLiveDownloadAndMoveAcrossSymlinkRoots(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "models-link")
	if err := os.Symlink(root, alias); err != nil {
		t.Skip(err)
	}
	dir := config.ModelManagerDir{ID: "ssd", Path: alias}
	dest, err := targetPath(dir, "org/repo", "m.gguf")
	if err != nil {
		t.Fatal(err)
	}
	url := "https://huggingface.co/org/repo/resolve/abc/m.gguf"
	downloadPart := partialPath(dest, url)
	if err := os.MkdirAll(filepath.Dir(downloadPart), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(downloadPart, []byte("download"), 0600); err != nil {
		t.Fatal(err)
	}
	moveRel := "move/part.gguf.part"
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, moveRel)), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, moveRel), []byte("move"), 0600); err != nil {
		t.Fatal(err)
	}
	m := New("", "", nil)
	defer m.queue.closePersistence()
	m.queue.mu.Lock()
	m.queue.tasks["1"] = &Task{ID: "1", Kind: "download", State: TaskRunning, Resume: &DownloadResume{Dir: "ssd", Repo: "org/repo", Files: []DownloadPart{{File: "m.gguf", Dest: dest, URL: url}}}}
	m.queue.tasks["2"] = &Task{ID: "2", Kind: "move", State: TaskRunning, MoveTargetDir: "ssd", MovePartPaths: []string{moveRel}}
	m.queue.order = []string{"1", "2"}
	m.queue.mu.Unlock()
	cfg := config.Config{}
	cfg.ModelManager.Dirs = []config.ModelManagerDir{dir}
	if got := m.orphanParts(cfg); len(got) != 0 {
		t.Fatalf("active files shown as orphan: %+v", got)
	}
	unknown := filepath.Join(root, "stray.part")
	_ = os.WriteFile(unknown, []byte("stray"), 0600)
	listed := m.orphanParts(cfg)
	if len(listed) != 1 || listed[0].Path != unknown {
		t.Fatalf("orphan listing=%+v", listed)
	}
	m.queue.mu.Lock()
	m.queue.tasks["3"] = &Task{ID: "3", Kind: "move", State: TaskRunning, MoveTargetDir: "ssd", MovePartPaths: []string{"stray.part"}}
	m.queue.order = append(m.queue.order, "3")
	m.queue.mu.Unlock()
	if err := m.deleteOrphan(cfg, unknown); err == nil {
		t.Fatal("deleted a part that became live after listing")
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Fatalf("live part was removed: %v", err)
	}
}

func TestTaskQueue_QuarantinesCorruptState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.json")
	if err := os.WriteFile(path, []byte("{bad json"), 0600); err != nil {
		t.Fatal(err)
	}
	q := newTaskQueueAt(path, nil)
	defer q.closePersistence()
	if got := q.list(); len(got) != 1 || got[0].Kind != "queue-error" {
		t.Fatalf("queue warning = %+v", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt queue remains at original path: %v", err)
	}
	matches, err := filepath.Glob(path + ".corrupt-*")
	if err != nil || len(matches) != 1 {
		t.Fatalf("quarantine files=%v err=%v", matches, err)
	}
}

func TestModelManager_DownloadGuards(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "model.gguf")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("abcd")) }))
	defer server.Close()
	client := &hfClient{token: func() string { return "" }, http: server.Client()}
	run := func(ctx context.Context, file string, n int64, sum string) error {
		return downloadFile(ctx, client, server.URL, file, n, sum, func(int64) {})
	}
	if err := run(t.Context(), dest, 2, ""); err == nil {
		t.Fatal("oversized response accepted")
	}
	if fi, err := os.Stat(partialPath(dest, server.URL)); err != nil || fi.Size() > 2 {
		t.Fatal("wrote past expected size")
	}
	target := filepath.Join(t.TempDir(), "existing")
	if err := os.WriteFile(target, []byte("ab"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), target, 2, strings.Repeat("0", 64)); err == nil {
		t.Fatal("unchecked existing file")
	}
	if err := os.Symlink(target, partialPath(dest+"2", server.URL)); err == nil {
		if err := run(t.Context(), dest+"2", 4, ""); err == nil {
			t.Fatal("symlink accepted")
		}
		if data, _ := os.ReadFile(target); string(data) != "ab" {
			t.Fatal("outside file changed")
		}
	}
	// A complete partial is installed only if no cancel arrives after the
	// rehash; a control without the cancel installs it.
	for _, cancelLate := range []bool{true, false} {
		final := filepath.Join(t.TempDir(), "complete.gguf")
		if err := os.WriteFile(partialPath(final, server.URL), []byte("abcd"), 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		err := downloadFile(ctx, client, server.URL, final, 4, "", func(n int64) {
			if cancelLate && n == 4 {
				cancel()
			}
		})
		cancel()
		_, statErr := os.Stat(final)
		if cancelLate && (!errors.Is(err, context.Canceled) || statErr == nil) {
			t.Fatalf("cancelled download promoted: %v", err)
		}
		if !cancelLate && (err != nil || statErr != nil) {
			t.Fatalf("complete partial not installed: %v %v", err, statErr)
		}
	}
}

func TestModelManager_PrivateBackupsAndAuthThrottle(t *testing.T) {
	m, path, _, _ := newTestManager(t, true, []string{"secret"})
	a, err := backupConfig(path, []byte("first"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := backupConfig(path, []byte("second"))
	if err != nil || a == b {
		t.Fatal("backup collision")
	}
	if st, err := os.Stat(a); err != nil || st.Mode().Perm()&0077 != 0 {
		t.Fatal("backup permissions")
	}
	for i := 0; i < 10; i++ {
		call(m, "GET", "/api/manager/tasks", "wrong", nil, nil)
	}
	if w := call(m, "GET", "/api/manager/tasks", "wrong", nil, nil); w.Code != 429 {
		t.Fatal(w.Code)
	}
}

type cancelOnSecondErrContext struct {
	context.Context
	calls atomic.Int32
}

func (c *cancelOnSecondErrContext) Err() error {
	if c.calls.Add(1) >= 2 {
		return context.Canceled
	}
	return nil
}

func TestModelManager_CancelAfterConfigBackupRemovesBackup(t *testing.T) {
	m, path, raw, _ := newTestManager(t, true, []string{"secret"})
	ctx := &cancelOnSecondErrContext{Context: context.Background()}
	_, err := m.changeConfig("test", configChange{
		ctx:    ctx,
		action: "test",
		edit:   func(raw []byte) ([]byte, error) { return raw, nil },
		check:  func(config.Config) error { return nil },
		done:   func(config.Config) bool { return true },
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("changeConfig error = %v, want context.Canceled", err)
	}
	backups, err := filepath.Glob(path + ".bak-manager-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 0 {
		t.Fatalf("cancelled config edit left backups %v (original config size %d)", backups, len(raw))
	}
}

func TestModelManager_RegistrationAfterRoutingSave(t *testing.T) {
	raw, err := setRouting([]byte(routingConfig), routingRequest{Use: "group"})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{string(raw), strings.Replace(routingConfig, "members:\n      - \"a\"\n      - \"b\"", "members: []", 1)} {
		p := &RegisterPlan{Name: "added", Group: "g", Cmd: "llama-server --model " + launchPath("/mnt/Model Storage/m.gguf")}
		next, _, err := insertModel([]byte(input), p, "registration")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = removeModels(next, []string{"added"}); err != nil {
			t.Fatal(err)
		}
		if !referencesFile(p.Cmd, "/mnt/Model Storage/m.gguf") || referencesFile(p.Cmd, "/mnt/Model Storage/m.ggu") {
			t.Fatal("inexact reference")
		}
	}
}

func TestModelManager_TemplateDefaultsAndPools(t *testing.T) {
	var mm config.ModelManagerConfig
	if err := yaml.Unmarshal([]byte("allowedFlags: []\ntemplates:\n  a: {ttl: 0, maxCtx: 4096}\n  b: {}"), &mm); err != nil {
		t.Fatal(err)
	}
	mm = mm.WithDefaults()
	if mm.Templates["a"].TTL != 0 || mm.Templates["a"].DefaultCtx != 4096 || mm.Templates["b"].TTL != 600 || len(mm.AllowedFlags) != 0 {
		t.Fatal(mm)
	}
	raw := strings.Replace(routingConfig, "{vram: 1}", "{vram: 1, ram: 77, custom: 2}", 1) + "routing:\n  router:\n    settings:\n      capacity:\n        pools: {ram: 88, custom: 3}\n"
	out, err := setRouting([]byte(raw), routingRequest{Pools: map[string]int64{"vram": 500}, Models: map[string]map[string]int64{"b": {"vram": 10}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"custom: 2", "custom: 3", "ram: 77", "ram: 88"} {
		if !bytes.Contains(out, []byte(s)) {
			t.Fatalf("lost %s", s)
		}
	}
}

func TestModelManager_EmptyRegistrationCycle(t *testing.T) {
	raw := []byte("models: {}\ngroups:\n  idle:\n    members: []\n  large:\n    members: []\n")
	p := &RegisterPlan{Name: "example", Group: "large", Cmd: "llama-server -m /m/model.gguf"}
	for i := range 2 {
		next, diff, err := insertModel(raw, p, "first entry")
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && (!strings.Contains(diff, "-       models: {}\n+    1  models:") || !strings.Contains(diff, "-           members: []\n+   11      members:")) {
			t.Fatalf("preview hides the expanded containers:\n%s", diff)
		}
		raw, err = removeModels(next, []string{p.Name})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestModelManager_RevisionAndRange(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "model.gguf")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 1-3/4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("abc"))
	}))
	defer server.Close()
	if partialPath(dest, "old") == partialPath(dest, server.URL) {
		t.Fatal("partial reused across revisions")
	}
	client := &hfClient{token: func() string { return "" }, http: server.Client()}
	if err := downloadFile(t.Context(), client, server.URL, dest, 3, "", func(int64) {}); err == nil || !strings.Contains(err.Error(), "Content-Range") {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := downloadedBytes(dest, server.URL, 3); err == nil {
		t.Fatal("short installed file accepted")
	}
}

func TestModelManager_MoveRootAndCancellation(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	src := filepath.Join(t.TempDir(), "m.gguf")
	if err := os.WriteFile(src, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if os.Symlink(outside, filepath.Join(dir, "other")) == nil {
		if err := copyFile(t.Context(), root, src, "other/x.gguf", func(int64) {}); err == nil {
			t.Fatal("escaped move root")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := copyFile(ctx, root, src, "x.gguf", func(int64) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled copy: %v", err)
	}
	for _, name := range []string{"x.gguf", "x.gguf.part"} {
		if _, err := root.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("%s left after cancellation", name)
		}
	}
}

func TestModelManager_LocalRejectsRenamedShardLinks(t *testing.T) {
	d := t.TempDir()
	first := filepath.Join(d, "m-00001-of-00002.gguf")
	for _, f := range []string{first, filepath.Join(d, "weights.gguf")} {
		if err := os.WriteFile(f, []byte("w"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("weights.gguf", filepath.Join(d, "m-00002-of-00002.gguf")); err != nil {
		t.Skip(err)
	}
	mm := config.ModelManagerConfig{Dirs: []config.ModelManagerDir{{ID: "a", Path: d}}}
	if _, err := resolveLocal(mm, "a", first); err == nil {
		t.Fatal("a shard linked to another name was accepted")
	}
}

// runMove registers a.gguf in dir a by the spelling arg, moves it to dir b
// and returns the finished task. onReload runs before each reload.
// usesPath reports whether model m1 in the config at cfgPath has p as a
// command argument, decoded as the loader reads it.
func usesPath(cfgPath, p string) bool {
	c, err := config.LoadConfig(cfgPath)
	if err != nil {
		return false
	}
	args, _ := config.SanitizeCommand(c.Models["m1"].Cmd)
	return slices.Contains(args, p)
}

func runMove(t *testing.T, arg func(src string) string, onReload func(cfgPath, moved string)) (Task, string, string, string) {
	a, b, cfgDir := t.TempDir(), t.TempDir(), t.TempDir()
	reg := filepath.Join(a, "m.gguf")
	moved := filepath.Join(b, "m.gguf")
	if err := os.WriteFile(reg, []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	yamlCfg := fmt.Sprintf("models:\n  \"m1\":\n    cmd: %s\nmodelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs:\n    - {id: a, path: %s}\n    - {id: b, path: %s}\n", cmdYAML(arg(reg)), a, b)
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	var m *Manager
	m = New(cfgPath, "", func() {
		onReload(cfgPath, moved)
		if c, err := config.LoadConfig(cfgPath); err == nil {
			m.Attach(c, &fakeRuntime{})
		}
	})
	m.reload()
	w := call(m, "POST", "/api/manager/local/move", "secret", localRequest{Dir: "a", Path: reg, To: "b"}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("move: %d %s", w.Code, w.Body)
	}
	var task Task
	_ = json.Unmarshal(w.Body.Bytes(), &task)
	for i := 0; i < 200 && task.State != TaskDone && task.State != TaskFailed; i++ {
		time.Sleep(50 * time.Millisecond)
		for _, x := range m.queue.list() {
			if x.ID == task.ID {
				task = x
			}
		}
	}
	return task, reg, moved, cfgPath
}

func TestModelManager_MoveKeepsSourceWhenCopyDisappears(t *testing.T) {
	task, reg, _, _ := runMove(t, func(p string) string { return p }, func(cfgPath, moved string) {
		// Something removes the copy while the server reloads.
		if usesPath(cfgPath, moved) {
			if err := os.Remove(moved); err != nil {
				t.Errorf("removing the copy: %v", err)
			}
		}
	})
	if task.State != TaskFailed {
		t.Fatalf("move with a missing copy ended %s", task.State)
	}
	if _, err := os.Stat(reg); err != nil {
		t.Fatal("source removed although the copy is gone")
	}
}

func TestModelManager_MoveRewritesRelativePath(t *testing.T) {
	relative := func(p string) string {
		wd, _ := os.Getwd()
		rel, err := filepath.Rel(wd, p)
		if err != nil {
			t.Skip(err)
		}
		return rel
	}
	task, _, moved, cfgPath := runMove(t, relative, func(string, string) {})
	if task.State != TaskDone || !usesPath(cfgPath, moved) {
		raw, _ := os.ReadFile(cfgPath)
		t.Fatalf("task %s %s; config:\n%s", task.State, task.Error, raw)
	}
}

func TestModelManager_PlacementOverrides(t *testing.T) {
	p := parsePlacement("llama-server --device none --mmproj-device CUDA0 -ot ^blk[.]0[.]=CUDA0 -ncmoe 2147483647")
	if p.mmprojCPU || p.cpuTensor("blk.0.weight", 10) || !p.cpuTensor("blk.1.weight", 10) || len(p.overrides) != 2 {
		t.Fatal("explicit device or tensor override ignored")
	}
}

func TestModelManager_PlacementProjectorFlags(t *testing.T) {
	for cmd, cpu := range map[string]bool{
		"llama-server --mmproj-device CUDA0 --no-mmproj-offload": true,
		"llama-server --no-mmproj-offload --mmproj-device CUDA0": false,
		"llama-server --mmproj-device none":                      true,
		"llama-server --mmproj-device CUDA0":                     false,
		"llama-server --device none":                             true,
	} {
		if p := parsePlacement(cmd); p.mmprojCPU != cpu {
			t.Errorf("%s: projector on CPU = %v, want %v", cmd, p.mmprojCPU, cpu)
		}
	}
}

func TestModelManager_PlacementLastFlagWins(t *testing.T) {
	for cmd, want := range map[string]struct{ kvCPU, mapped bool }{
		"llama-server -nkvo -kvo":                 {false, true},
		"llama-server --kv-offload -nkvo":         {true, true},
		"llama-server --load-mode none --mmap":    {false, true},
		"llama-server --no-direct-io":             {false, false},
		"llama-server --direct-io":                {false, false},
		"llama-server --no-mmap --load-mode mmap": {false, true},
	} {
		if p := parsePlacement(cmd); p.kvCPU != want.kvCPU || p.mapped != want.mapped {
			t.Errorf("%s: kvCPU=%v mapped=%v, want %+v", cmd, p.kvCPU, p.mapped, want)
		}
	}
	if p := parsePlacement("llama-server --gpu_layers 0"); p.ngl != 0 {
		t.Errorf("--gpu_layers 0 gave ngl %d", p.ngl)
	}
}

func TestModelManager_FragmentTemplate(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(base, []byte(sampleConfig+"modelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extra.yaml"), []byte("modelManager:\n  templates:\n    extra:\n      cmd: llama-server\n      group: large\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var m *Manager
	rt := &fakeRuntime{}
	m = New(base, dir, func() {
		if cfg, err := config.LoadConfigSources(base, dir); err == nil {
			m.Attach(cfg, rt)
		}
	})
	t.Cleanup(m.queue.closePersistence)
	m.reload()
	get := call(m, "GET", "/api/manager/settings", "secret", nil, nil)
	var response struct {
		ConfigSha string
		Settings  settings
	}
	if get.Code != 200 || json.Unmarshal(get.Body.Bytes(), &response) != nil || len(response.Settings.Templates) > 0 {
		t.Fatal(get.Body.String())
	}
	response.Settings.RAMGiB = 16
	w := call(m, "POST", "/api/manager/settings", "secret", response, nil)
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	for range 200 {
		task := m.queue.list()[0]
		if task.State == TaskFailed {
			t.Fatal(task.Error)
		}
		if task.State == TaskDone {
			cfg, _ := m.state()
			if cfg.ModelManager.RAMGiB != 16 || cfg.ModelManager.Templates["extra"].Cmd != "llama-server" {
				t.Fatal("fragment changed")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("reload timeout")
}

func TestModelManager_CancelRacesFinalInstall(t *testing.T) {
	q := &taskQueue{tasks: map[string]*Task{}}
	ctx, cancel := context.WithCancel(context.Background())
	task := &Task{ID: "1", State: TaskRunning, cancel: cancel}
	q.tasks["1"] = task
	if err := q.commit(ctx, task); err != nil || q.cancel("1") {
		t.Fatal("a cancel after the install point was accepted")
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	task2 := &Task{ID: "2", State: TaskRunning, cancel: cancel2}
	q.tasks["2"] = task2
	if !q.cancel("2") || q.commit(ctx2, task2) == nil {
		t.Fatal("the install went ahead after a cancel won")
	}
}

func TestModelManager_TTLSaveKeepsRouterOnDisk(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	mmText := "modelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs: []\n"
	if err := os.WriteFile(cfgPath, []byte(routingConfig+mmText), 0o600); err != nil {
		t.Fatal(err)
	}
	var m *Manager
	m = New(cfgPath, "", func() {
		if c, err := config.LoadConfig(cfgPath); err == nil {
			m.Attach(c, &fakeRuntime{})
		}
	})
	m.reload()
	// The capacity router is saved but not loaded yet (no config watching).
	onDisk, err := setRouting([]byte(routingConfig+mmText), routingRequest{Use: "capacity", Pools: map[string]int64{"vram": 1000}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, onDisk, 0o600); err != nil {
		t.Fatal(err)
	}
	req := routingRequest{ConfigSHA: sha(onDisk), TTLs: map[string]int{"a": 30}}
	if w := call(m, "POST", "/api/manager/routing", "secret", req, nil); w.Code != http.StatusAccepted {
		t.Fatalf("ttl save refused: %d %s", w.Code, w.Body)
	}
	for i := 0; i < 200 && m.queue.active(""); i++ {
		time.Sleep(25 * time.Millisecond)
	}
	if c, _ := m.state(); c.Routing.Router.Use != "capacity" || c.Models["a"].UnloadAfter != 30 {
		t.Fatalf("saved router %q ttl %d", c.Routing.Router.Use, c.Models["a"].UnloadAfter)
	}
}

func TestModelManager_SettingsKeepFragmentOwnedValues(t *testing.T) {
	cold := t.TempDir()
	dir := t.TempDir()
	base := filepath.Join(t.TempDir(), "config.yaml")
	primary := sampleConfig + "modelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs: []\n  templates:\n    p40:\n      cmd: llama-server\n      group: large\n      kvTypes: [q8_0]\n"
	if err := os.WriteFile(base, []byte(primary), 0600); err != nil {
		t.Fatal(err)
	}
	fragment := fmt.Sprintf("modelManager:\n  dirs:\n    - {id: cold, path: %s}\n  templates:\n    p40:\n      kvTypes: [f16]\n", cold)
	if err := os.WriteFile(filepath.Join(dir, "extra.yaml"), []byte(fragment), 0600); err != nil {
		t.Fatal(err)
	}
	var m *Manager
	m = New(base, dir, func() {
		if cfg, err := config.LoadConfigSources(base, dir); err == nil {
			m.Attach(cfg, &fakeRuntime{})
		}
	})
	m.reload()
	load := func() (r struct {
		ConfigSha string
		Settings  settings
	}) {
		get := call(m, "GET", "/api/manager/settings", "secret", nil, nil)
		if get.Code != 200 || json.Unmarshal(get.Body.Bytes(), &r) != nil {
			t.Fatal(get.Body.String())
		}
		return r
	}
	// A RAM-only edit sends the fragment's disk back unchanged.
	r := load()
	r.Settings.RAMGiB = 16
	if w := call(m, "POST", "/api/manager/settings", "secret", r, nil); w.Code != 202 {
		t.Fatalf("ram edit blocked by a fragment disk: %s", w.Body)
	}
	for i := 0; i < 200 && m.queue.active(""); i++ {
		time.Sleep(25 * time.Millisecond)
	}
	if task := m.queue.list()[0]; task.State != TaskDone {
		t.Fatalf("ram edit %s: %s", task.State, task.Error)
	}
	if c, _ := m.state(); c.ModelManager.RAMGiB != 16 || !slices.Equal(c.ModelManager.Templates["p40"].KVTypes, []string{"q8_0", "f16"}) {
		t.Fatalf("saved %+v", c.ModelManager)
	}
	r = load()
	r.Settings.Dirs[0].Label = "renamed"
	if w := call(m, "POST", "/api/manager/settings", "secret", r, nil); w.Code != http.StatusForbidden {
		t.Fatalf("fragment disk edited in the primary: %d %s", w.Code, w.Body)
	}
	// Removing a KV type the fragment adds cannot be saved from the primary.
	r = load()
	tpl := r.Settings.Templates["p40"]
	tpl.KVTypes = []string{"q8_0"}
	r.Settings.Templates["p40"] = tpl
	if w := call(m, "POST", "/api/manager/settings", "secret", r, nil); w.Code != http.StatusForbidden {
		t.Fatalf("save reported although the fragment keeps f16: %d %s", w.Code, w.Body)
	}
}

func TestModelManager_SettingsKeepFragmentLists(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(t.TempDir(), "config.yaml")
	primary := sampleConfig + "modelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs: []\n  templates:\n    p40:\n      cmd: llama-server\n      group: large\n"
	if err := os.WriteFile(base, []byte(primary), 0600); err != nil {
		t.Fatal(err)
	}
	// The fragment's KV type comes from an env macro, as the loader allows.
	t.Setenv("MM_TEST_KV", "q8_0")
	fragment := "modelManager:\n  allowedFlags: [--temp]\n  templates:\n    p40:\n      kvTypes: ['${env.MM_TEST_KV}']\n"
	if err := os.WriteFile(filepath.Join(dir, "extra.yaml"), []byte(fragment), 0600); err != nil {
		t.Fatal(err)
	}
	var m *Manager
	m = New(base, dir, func() {
		if cfg, err := config.LoadConfigSources(base, dir); err == nil {
			m.Attach(cfg, &fakeRuntime{})
		}
	})
	defer m.queue.closePersistence()
	m.reload()
	// Two saves in a row: the fragment's lists are never copied to the primary.
	for i := range 2 {
		var r struct {
			ConfigSha string
			Settings  settings
		}
		get := call(m, "GET", "/api/manager/settings", "secret", nil, nil)
		if get.Code != 200 || json.Unmarshal(get.Body.Bytes(), &r) != nil {
			t.Fatal(get.Body.String())
		}
		r.Settings.RAMGiB = float64(8 + i)
		if w := call(m, "POST", "/api/manager/settings", "secret", r, nil); w.Code != 202 {
			t.Fatalf("save %d: %d %s", i, w.Code, w.Body)
		}
		for j := 0; j < 200 && m.queue.active(""); j++ {
			time.Sleep(25 * time.Millisecond)
		}
		if task := m.queue.list()[0]; task.State != TaskDone {
			t.Fatalf("save %d %s: %s", i, task.State, task.Error)
		}
		if err := m.queue.flushPersist(); err != nil {
			t.Fatal(err)
		}
	}
	c, _ := m.state()
	if !slices.Equal(c.ModelManager.AllowedFlags, []string{"--temp"}) || !slices.Equal(c.ModelManager.Templates["p40"].KVTypes, []string{"q8_0"}) {
		t.Fatalf("fragment lists repeated: %+v", c.ModelManager)
	}
}

func TestModelManager_InstallWithoutHardLinks(t *testing.T) {
	old := linkFile
	linkFile = func(*os.Root, string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	defer func() { linkFile = old }()
	d := t.TempDir()
	root, err := os.OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, f := range []string{"a.part", "b.part"} {
		_ = os.WriteFile(filepath.Join(d, f), []byte(f), 0o644)
	}
	if linked, err := install(root, "a.part", "m.gguf"); err != nil || linked {
		t.Fatalf("rename fallback: linked=%v %v", linked, err)
	}
	if b, _ := os.ReadFile(filepath.Join(d, "m.gguf")); string(b) != "a.part" {
		t.Fatalf("installed %q", b)
	}
	if _, err := install(root, "b.part", "m.gguf"); err == nil {
		t.Fatal("fallback replaced an existing file")
	}
	if b, _ := os.ReadFile(filepath.Join(d, "m.gguf")); string(b) != "a.part" {
		t.Fatalf("existing file replaced: %q", b)
	}
}

func TestModelManager_InstallReplacesEmptyFallbackPlaceholder(t *testing.T) {
	old := linkFile
	linkFile = func(*os.Root, string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	defer func() { linkFile = old }()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.WriteFile(filepath.Join(dir, "model.part"), []byte("complete model"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "model.gguf"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if linked, err := install(root, "model.part", "model.gguf"); err != nil || linked {
		t.Fatalf("retry after empty placeholder: linked=%v err=%v", linked, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "model.gguf")); err != nil || string(got) != "complete model" {
		t.Fatalf("installed file = %q, err=%v", got, err)
	}
}

func TestModelManager_LocalSourceRelinkedDuringTask(t *testing.T) {
	d := t.TempDir()
	a, b := filepath.Join(d, "a", "m.gguf"), filepath.Join(d, "b", "m.gguf")
	for _, f := range []string{a, b} {
		_ = os.MkdirAll(filepath.Dir(f), 0o755)
		_ = os.WriteFile(f, []byte("w"), 0o644)
	}
	link := filepath.Join(d, "p")
	if err := os.Symlink(filepath.Dir(a), link); err != nil {
		t.Skip(err)
	}
	mm := config.ModelManagerConfig{Dirs: []config.ModelManagerDir{{ID: "d", Path: d}}}
	lm, err := resolveLocal(mm, "d", filepath.Join(link, "m.gguf"))
	if err != nil {
		t.Fatal(err)
	}
	if err := lm.unchanged(); err != nil {
		t.Fatalf("in-root link rejected: %v", err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(b), link); err != nil {
		t.Fatal(err)
	}
	if err := lm.unchanged(); err == nil {
		t.Fatal("retargeted link accepted: the config would no longer use the files the task checked")
	}
}

func TestModelManager_CleanupKeepsNestedDiskRoot(t *testing.T) {
	root := t.TempDir()
	cold := filepath.Join(root, "cold")
	dir := filepath.Join(cold, "org", "repo")
	_ = os.MkdirAll(dir, 0o755)
	removeEmptyParents(root, dir, []string{root, cold})
	if _, err := os.Stat(cold); err != nil {
		t.Fatal("configured disk root removed")
	}
	if _, err := os.Stat(filepath.Join(cold, "org")); err == nil {
		t.Fatal("empty directories kept")
	}
}

// Behind a reverse proxy every client shares one transport address, so a
// throttle that also refused valid keys would let anyone lock the operator
// out. A long key cannot be guessed, so it is checked even while throttled;
// short keys keep the hard limit.
func TestModelManager_AuthThrottleKeepsStrongKey(t *testing.T) {
	strong := "k3y-0123456789abcdefghijkl"
	m, _, _, _ := newTestManager(t, true, []string{strong})
	for i := 0; i < 11; i++ {
		call(m, "GET", "/api/manager/tasks", "wrong", nil, nil)
	}
	if w := call(m, "GET", "/api/manager/tasks", "wrong", nil, nil); w.Code != 429 {
		t.Fatalf("wrong key while throttled: %d", w.Code)
	}
	if w := call(m, "GET", "/api/manager/tasks", strong, nil, nil); w.Code != 200 {
		t.Fatalf("strong key while throttled: %d %s", w.Code, w.Body.String())
	}
	weak, _, _, _ := newTestManager(t, true, []string{"secret"})
	for i := 0; i < 11; i++ {
		call(weak, "GET", "/api/manager/tasks", "wrong", nil, nil)
	}
	if w := call(weak, "GET", "/api/manager/tasks", "secret", nil, nil); w.Code != 429 {
		t.Fatalf("short key while throttled: %d", w.Code)
	}
}

// A file named in env (LLAMA_ARG_MODEL) or inside a comma-separated list is
// in use; Delete and Move must not treat it as unregistered.
func TestModelManager_RegisteredByEnvAndLists(t *testing.T) {
	d := t.TempDir()
	env, a, b := filepath.Join(d, "env.gguf"), filepath.Join(d, "a.gguf"), filepath.Join(d, "b.gguf")
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"e": {Cmd: "llama-server --port 1", Env: []string{"LLAMA_ARG_MODEL=" + env}},
		"s": {Cmd: "llama-server --port 2 --shard " + a + "," + b},
	}}
	if got := registeredBy(cfg, env); !slices.Equal(got, []string{"e"}) {
		t.Fatalf("env model: %v", got)
	}
	if got := registeredBy(cfg, b); !slices.Equal(got, []string{"s"}) {
		t.Fatalf("listed shard: %v", got)
	}
	for id, mc := range cfg.Models {
		if !usesDirectory(mc, d) {
			t.Fatalf("%s does not use %s", id, d)
		}
	}
}

// A copy rewritten in place keeps its inode and size; Move must still refuse
// to remove the source.
func TestModelManager_MoveKeepsSourceWhenCopyRewritten(t *testing.T) {
	task, reg, _, _ := runMove(t, func(p string) string { return p }, func(cfgPath, moved string) {
		if usesPath(cfgPath, moved) {
			f, err := os.OpenFile(moved, os.O_WRONLY, 0)
			if err != nil {
				return
			}
			f.WriteString("WEIGHTS")
			f.Close()
			later := time.Now().Add(time.Hour)
			os.Chtimes(moved, later, later)
		}
	})
	if task.State != TaskFailed {
		t.Fatalf("move with a rewritten copy ended %s", task.State)
	}
	if _, err := os.Stat(reg); err != nil {
		t.Fatal("source removed although the copy changed")
	}
}

// Without a checksum a file of the right size may be another revision; it
// must not be reported as the requested download.
func TestModelManager_DownloadRefusesUnverifiedExisting(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "m.gguf")
	if err := os.WriteFile(dest, []byte("revisionA"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := downloadFile(context.Background(), nil, "https://example.invalid/m.gguf", dest, 9, "", func(int64) {})
	if err == nil {
		t.Fatal("same-size file without checksum reused")
	}
	if raw, _ := os.ReadFile(dest); string(raw) != "revisionA" {
		t.Fatal("existing file changed")
	}
}

// Members written as a YAML alias still belong to their group.
func TestModelManager_CapacitiesResolveAliasedMembers(t *testing.T) {
	raw := []byte("models:\n  a: {cmd: llama-server --port 1}\n  b: {cmd: llama-server --port 2}\nx-big: &big [a, b]\ngroups:\n  large:\n    members: *big\n")
	cfg := config.Config{Models: map[string]config.ModelConfig{"a": {Cmd: "llama-server --port 1"}, "b": {Cmd: "llama-server --port 2"}}}
	m := New("", "", nil)
	for _, c := range m.capacities(cfg, raw, false, 0, 0) {
		if c.Group != "large" {
			t.Fatalf("%s in group %q", c.ID, c.Group)
		}
	}
}

// llama-server without -np (or with -np -1) runs 4 sequences with a unified
// KV cache; the estimate must charge sliding-window and recurrent state for 4.
// -mmdev is the short form of --mmproj-device.
func TestModelManager_PlacementParallelAndProjectorDevice(t *testing.T) {
	for cmd, want := range map[string]int{"llama-server": 4, "llama-server -np -1": 4, "llama-server -np 1": 1, "llama-server --parallel 2": 2} {
		if got := parsePlacement(cmd).seqs; got != want {
			t.Fatalf("%q: %d sequences, want %d", cmd, got, want)
		}
	}
	if !parsePlacement("llama-server -mmdev none").mmprojCPU || parsePlacement("llama-server -mmdev CUDA0").mmprojCPU {
		t.Fatal("-mmdev not read as the projector device")
	}
}

// A projector is named by its file, not by a directory it sits in.
func TestModelManager_RepoProjectorByFilename(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"sha":"%s","siblings":[{"rfilename":"mmproj-tests/model.gguf","size":10},{"rfilename":"mmproj-tests/mmproj.gguf","size":5}]}`, strings.Repeat("a", 40))
	}))
	defer srv.Close()
	c := &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	info, err := c.repoInfo(context.Background(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range info.Quants {
		if q.MMProj != strings.HasPrefix(path.Base(q.Files[0]), "mmproj") {
			t.Fatalf("%s: mmproj %v", q.Files[0], q.MMProj)
		}
	}
}

// A 206 reporting another total size than the catalog is not the expected file.
func TestModelManager_RangeReaderChecksTotal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f", fileTime, bytes.NewReader(make([]byte, 100)))
	}))
	defer srv.Close()
	c := &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	rr := &rangeReader{ctx: context.Background(), c: c, url: srv.URL + "/f", chunk: 16, limit: 1 << 20, size: 200}
	if _, err := io.ReadAll(rr); err == nil {
		t.Fatal("total size mismatch accepted")
	}
}

// The projector role is checked the same way by Estimate and Download, before
// fetching headers or queueing files.
func TestModelManager_ProjectorRoleChecked(t *testing.T) {
	sha := strings.Repeat("b", 40)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/models/") {
			fmt.Fprintf(w, `{"sha":"%s","siblings":[{"rfilename":"a-Q4.gguf","size":10},{"rfilename":"b-Q8.gguf","size":10},{"rfilename":"mmproj-f16.gguf","size":5}]}`, sha)
			return
		}
		t.Errorf("fetched %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	m, _, _, _ := newTestManager(t, true, []string{"secret"})
	m.hf = &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	for _, proj := range []string{"b-Q8", "nope"} {
		w := call(m, "GET", "/api/manager/estimate?repo=o/r&quant=a-Q4&template=p40&mmproj="+proj, "secret", nil, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("estimate mmproj=%s: %d %s", proj, w.Code, w.Body)
		}
		w = call(m, "POST", "/api/manager/download", "secret", downloadRequest{Repo: "o/r", Quant: "a-Q4", MMProj: proj, Dir: "cold"}, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("download mmproj=%s: %d %s", proj, w.Code, w.Body)
		}
	}
}

// A file name selects its own quant even when a split set and a single file
// share the quant name.
func TestModelManager_FindQuantByFile(t *testing.T) {
	info := &RepoInfo{Quants: []Quant{{Name: "m", Files: []string{"m.gguf"}}, {Name: "m", Files: []string{"m-00001-of-00002.gguf", "m-00002-of-00002.gguf"}}}}
	if q, ok := findQuant(info, "m-00002-of-00002.gguf"); !ok || len(q.Files) != 2 {
		t.Fatalf("split file resolved to %+v", q)
	}
	if q, ok := findQuant(info, "m.gguf"); !ok || len(q.Files) != 1 {
		t.Fatalf("single file resolved to %+v", q)
	}
}

// A fresh config with models: {} can still get groups; only model edits need
// a block mapping.
func TestModelManager_SetRoutingGroupsWithEmptyModels(t *testing.T) {
	groups := map[string]groupSpec{"g": {Swap: true, Exclusive: true}}
	out, err := setRouting([]byte("models: {}\n"), routingRequest{Groups: groups})
	if err != nil || !groupsMatch(fileGroupSpecs(out), groups) {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := setRouting([]byte("models: {}\n"), routingRequest{TTLs: map[string]int{"a": 60}}); err == nil {
		t.Fatal("model edit accepted on a flow mapping")
	}
}

func TestModelManager_ExistingDir(t *testing.T) {
	d := t.TempDir()
	if got := existingDir(filepath.Join(d, "org", "repo")); got != d {
		t.Fatalf("got %s, want %s", got, d)
	}
}

func TestSettings_RejectsEditingAutomaticTemplateContext(t *testing.T) {
	m, path, _, rt := newTestManager(t, true, []string{"secret"})
	raw := "modelManager:\n  enabled: true\n  apiKeys: [secret]\n  templates:\n    p40: {cmd: 'llama-server ${PORT}', group: large, defaultCtx: 4096, maxCtx: 8192, kvTypes: [q8_0], ttl: 30}\n" + sampleConfig
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m.Attach(cfg, rt)
	get := call(m, http.MethodGet, "/api/manager/settings", "secret", nil, nil)
	var response struct {
		ConfigSHA string   `json:"configSha"`
		Settings  settings `json:"settings"`
	}
	if get.Code != http.StatusOK || json.Unmarshal(get.Body.Bytes(), &response) != nil {
		t.Fatalf("settings: %d %s", get.Code, get.Body)
	}
	for name, template := range response.Settings.Templates {
		template.DefaultCtx++
		response.Settings.Templates[name] = template
		break
	}
	if w := call(m, http.MethodPost, "/api/manager/settings", "secret", response, nil); w.Code != http.StatusForbidden {
		t.Fatalf("default context edit was accepted: %d %s", w.Code, w.Body)
	}
}

// Pending work is bounded on its own; finished history does not make room.
func TestModelManager_QueueBoundsPendingWork(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	q := newTaskQueue(nil)
	run := func(ctx context.Context, t *Task) (any, error) { <-release; return nil, nil }
	for i := 0; i < maxPending; i++ {
		if _, err := q.add("download", "d", "x", run); err != nil {
			t.Fatalf("task %d: %v", i, err)
		}
	}
	if _, err := q.add("download", "d", "x", run); !errors.Is(err, errQueueFull) {
		t.Fatalf("task beyond the limit: %v", err)
	}
}

func TestModelManager_DownloadCanRunWhileConfigTaskWaits(t *testing.T) {
	q := newTaskQueue(nil)
	waiting, release, downloaded := make(chan struct{}), make(chan struct{}), make(chan struct{})
	first, err := q.add("settings", "settings", "test", func(ctx context.Context, task *Task) (any, error) {
		close(waiting)
		select {
		case <-release:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	<-waiting
	second, err := q.add("download", "download", "test", func(context.Context, *Task) (any, error) { close(downloaded); return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-downloaded:
	case <-time.After(time.Second):
		t.Fatal("download stayed blocked behind the waiting config task")
	}
	close(release)
	for i := 0; i < 100; i++ {
		states := map[string]TaskState{}
		for _, task := range q.list() {
			states[task.ID] = task.State
		}
		if states[first.ID] == TaskDone && states[second.ID] == TaskDone {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("tasks did not finish")
}

func TestTaskQueueSerializesDiskTasksWhileConfigTaskWaits(t *testing.T) {
	q := newTaskQueue(nil)
	configStarted := make(chan struct{})
	configRelease := make(chan struct{})
	_, err := q.add("settings", "config", "test", func(ctx context.Context, _ *Task) (any, error) {
		close(configStarted)
		select {
		case <-configRelease:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	<-configStarted
	started := []chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	releases := []chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	for i := range started {
		i := i
		if _, err := q.add("download", "disk", "test", func(context.Context, *Task) (any, error) {
			close(started[i])
			<-releases[i]
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-started[0]:
	case <-time.After(time.Second):
		t.Fatal("first disk task did not start")
	}
	select {
	case <-started[1]:
		t.Fatal("second disk task started concurrently")
	case <-time.After(30 * time.Millisecond):
	}
	close(releases[0])
	select {
	case <-started[1]:
	case <-time.After(time.Second):
		t.Fatal("second disk task did not start after the first")
	}
	select {
	case <-started[2]:
		t.Fatal("third disk task started concurrently")
	case <-time.After(30 * time.Millisecond):
	}
	close(releases[1])
	select {
	case <-started[2]:
	case <-time.After(time.Second):
		t.Fatal("third disk task did not start after the second")
	}
	close(releases[2])
	close(configRelease)
}

func TestDiskTaskYieldsTurnDuringConfigIdleWait(t *testing.T) {
	q := newTaskQueue(nil)
	waiting, diskTwoStarted, diskTwoRelease := make(chan struct{}), make(chan struct{}), make(chan struct{})
	diskThreeStarted, firstReacquired, firstRelease := make(chan struct{}), make(chan struct{}), make(chan struct{})
	resume := make(chan struct{})
	first, err := q.addDisk("", "/disk", 100, 0, 10, "move", "move", "test", func(ctx context.Context, task *Task) (any, error) {
		q.yieldDisk(task)
		close(waiting)
		select {
		case <-resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if err := q.acquireDisk(ctx, task); err != nil {
			return nil, err
		}
		close(firstReacquired)
		<-firstRelease
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-waiting
	second, err := q.addDisk("", "/disk", 100, 0, 10, "download", "download", "test", func(context.Context, *Task) (any, error) {
		close(diskTwoStarted)
		<-diskTwoRelease
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-diskTwoStarted:
	case <-time.After(time.Second):
		t.Fatal("later disk task did not run while move waited for config idleness")
	}
	third, err := q.addDisk("", "/disk", 100, 0, 10, "download", "third", "test", func(context.Context, *Task) (any, error) {
		close(diskThreeStarted)
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	close(resume)
	select {
	case <-time.After(30 * time.Millisecond):
	case <-diskTwoRelease:
		t.Fatal("unexpected release")
	}
	close(diskTwoRelease)
	select {
	case <-firstReacquired:
	case <-time.After(time.Second):
		t.Fatal("yielded disk task did not get the next disk turn")
	}
	select {
	case <-diskThreeStarted:
		t.Fatal("later download overtook the yielded task's cleanup")
	case <-time.After(30 * time.Millisecond):
	}
	close(firstRelease)
	for i := 0; i < 100; i++ {
		states := map[string]TaskState{}
		for _, task := range q.list() {
			states[task.ID] = task.State
		}
		if states[first.ID] == TaskDone && states[second.ID] == TaskDone && states[third.ID] == TaskDone {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("yielded disk task did not resume after later write")
}

func TestAcquireDiskReturnsForAlreadyHeldTurn(t *testing.T) {
	q := newTaskQueue(nil)
	task := &Task{ID: "held", diskSlotHeld: true}
	q.mu.Lock()
	q.diskRunning = true
	q.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := q.acquireDisk(ctx, task); err != nil {
		t.Fatalf("task that already owns the disk turn waited for itself: %v", err)
	}
}

func TestTaskQueueReservesOnlyRemainingDiskWrites(t *testing.T) {
	q := newTaskQueue(nil)
	release := make(chan struct{})
	started := make(chan *Task, 1)
	_, err := q.addDisk("", "/disk", 100, 0, 60, "download", "first", "test", func(ctx context.Context, task *Task) (any, error) {
		started <- task
		<-release
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	task := <-started
	q.update(task, func(task *Task) { task.ReservedBytes = 40 })
	if _, err := q.addDisk("", "/disk", 100, 0, 50, "download", "second", "test", func(context.Context, *Task) (any, error) { return nil, nil }); err != nil {
		t.Fatalf("rejected write that fits after first task made progress: %v", err)
	}
	close(release)
}

func TestDownloadTaskCanPauseAndResume(t *testing.T) {
	q := newTaskQueue(nil)
	started := make(chan struct{}, 2)
	firstRelease := make(chan struct{})
	task, err := q.add("download", "model", "test", func(ctx context.Context, task *Task) (any, error) {
		q.update(task, func(task *Task) {
			task.Resume = &DownloadResume{Repo: "org/model", SHA: "abc", Quant: "Q4", Dir: "ssd"}
		})
		started <- struct{}{}
		if task.BytesDone == 0 {
			q.update(task, func(task *Task) { task.BytesDone = 10; task.BytesTotal = 100 })
		}
		select {
		case <-firstRelease:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if !q.pause(task.ID) {
		t.Fatal("active download was not pausable")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		for _, current := range q.list() {
			if current.ID == task.ID && current.State == TaskPaused {
				goto paused
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("download did not enter paused state")
paused:
	if !q.resume(task.ID) {
		t.Fatal("paused download was not resumable")
	}
	<-started
	close(firstRelease)
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		for _, current := range q.list() {
			if current.ID == task.ID && current.State == TaskDone {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("resumed download did not finish")
}

func TestTaskQueueDispatchesDiskAndConfigTurnsTogether(t *testing.T) {
	q := newTaskQueue(nil)
	diskStarted, configStarted := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	if _, err := q.addDisk("", "/disk", 100, 0, 10, "download", "download", "test", func(context.Context, *Task) (any, error) {
		close(diskStarted)
		<-release
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.add("settings", "settings", "test", func(context.Context, *Task) (any, error) {
		close(configStarted)
		<-release
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-diskStarted:
	case <-time.After(time.Second):
		t.Fatal("disk task did not start")
	}
	select {
	case <-configStarted:
	case <-time.After(200 * time.Millisecond):
		close(release)
		t.Fatal("config task stayed queued behind unrelated disk work")
	}
	close(release)
}

func TestTaskQueueReservesSpaceForQueuedDiskWrites(t *testing.T) {
	q := newTaskQueue(nil)
	release := make(chan struct{})
	if _, err := q.addDisk("", "/disk-a", 100, 0, 60, "download", "first", "test", func(context.Context, *Task) (any, error) {
		<-release
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.addDisk("", "/disk-a", 100, 0, 50, "download", "second", "test", func(context.Context, *Task) (any, error) { return nil, nil }); !errors.Is(err, errDiskSpace) {
		t.Fatalf("accepted disk write exceeding free space after reservations: %v", err)
	}
	if _, err := q.addDisk("", "/disk-b", 100, 0, 50, "download", "other disk", "test", func(context.Context, *Task) (any, error) { return nil, nil }); err != nil {
		t.Fatalf("reservation leaked across disks: %v", err)
	}
	close(release)
}

func TestTaskQueueReservesSpaceAcrossDirectoriesOnSameDisk(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	if err := os.Mkdir(a, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(b, 0o755); err != nil {
		t.Fatal(err)
	}
	idA, err := diskIdentity(a)
	if err != nil {
		t.Fatal(err)
	}
	idB, err := diskIdentity(b)
	if err != nil {
		t.Fatal(err)
	}
	if idA != idB {
		t.Fatalf("same filesystem resolved to different device IDs: %q != %q", idA, idB)
	}
	q := newTaskQueue(nil)
	release := make(chan struct{})
	if _, err := q.addDisk("", idA, 100, 0, 60, "download", "first", "test", func(context.Context, *Task) (any, error) { <-release; return nil, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := q.addDisk("", idB, 100, 0, 60, "move", "second", "test", func(context.Context, *Task) (any, error) { return nil, nil }); !errors.Is(err, errDiskSpace) {
		t.Fatalf("same disk's reservations were split across directories: %v", err)
	}
	close(release)
}

func TestPlacementParsesDraftMTPFromSpecTypeList(t *testing.T) {
	p := parsePlacement("llama-server -np 2 --spec-type draft,ngram,draft-mtp --spec-draft-n-max 3")
	if !p.specMTP || p.specNMax != 3 || p.seqs != 2 {
		t.Fatalf("draft MTP list was not parsed: %+v", p)
	}
}

func TestWaitIdleConfigTurnCanBeCancelled(t *testing.T) {
	m := New("", "", nil)
	owner := &Task{Title: "earlier settings"}
	m.configTaskSem <- struct{}{}
	m.configTaskOwner.Store(owner)
	queued := &Task{Title: "later routing"}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if release, err := m.waitIdle(ctx, queued); err == nil || release != nil {
		t.Fatalf("waiting configuration task was not cancelled: gotRelease=%t err=%v", release != nil, err)
	}
	if len(m.configTaskSem) != 1 || queued.Message != "waiting for configuration task: earlier settings" {
		t.Fatalf("cancelled wait consumed the active turn or omitted blocker: sem=%d message=%q", len(m.configTaskSem), queued.Message)
	}
}

// The config is written only if -config still resolves to the file that was
// read and that file is unchanged, checked right before the replace.
func TestModelManager_SameConfigAtWrite(t *testing.T) {
	d := t.TempDir()
	a, b, link := filepath.Join(d, "a.yaml"), filepath.Join(d, "b.yaml"), filepath.Join(d, "current.yaml")
	os.WriteFile(a, []byte("models: {}\n"), 0o600)
	os.WriteFile(b, []byte("models: {}\n"), 0o600)
	if err := os.Symlink(a, link); err != nil {
		t.Skip(err)
	}
	m := New(link, "", nil)
	raw := []byte("models: {}\n")
	if err := writeFileAtomic(a, []byte("x: 1\n"), m.sameConfig(a, raw)); err != nil {
		t.Fatalf("unchanged config refused: %v", err)
	}
	os.WriteFile(a, raw, 0o600)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(a, []byte("x: 2\n"), m.sameConfig(a, raw)); err == nil {
		t.Fatal("wrote a.yaml after -config moved to b.yaml")
	}
	os.Remove(link)
	os.Symlink(a, link)
	os.WriteFile(a, []byte("edited: by hand\n"), 0o600)
	if err := writeFileAtomic(a, []byte("x: 3\n"), m.sameConfig(a, raw)); err == nil {
		t.Fatal("overwrote a hand edit")
	}
	if got, _ := os.ReadFile(a); string(got) != "edited: by hand\n" {
		t.Fatalf("config now %q", got)
	}
}

// A model from a -config-dir file cannot be edited in the primary file. The
// switch to Capacity accepts the values it already has and names the file
// to edit otherwise.
func TestModelManager_RoutingFragmentModels(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(t.TempDir(), "config.yaml")
	primary := sampleConfig + "modelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs: []\n"
	if err := os.WriteFile(base, []byte(primary), 0600); err != nil {
		t.Fatal(err)
	}
	fragment := "models:\n  f:\n    cmd: llama-server --port ${PORT} -m /m/f.gguf\n    capacities: {vram: 100}\n"
	if err := os.WriteFile(filepath.Join(dir, "extra.yaml"), []byte(fragment), 0600); err != nil {
		t.Fatal(err)
	}
	var m *Manager
	reloads := make(chan struct{}, 2)
	m = New(base, dir, func() {
		if cfg, err := config.LoadConfigSources(base, dir); err == nil {
			m.Attach(cfg, &fakeRuntime{})
			reloads <- struct{}{}
		}
	})
	t.Cleanup(m.queue.closePersistence)
	m.reload()
	<-reloads
	post := func(vram int64) *httptest.ResponseRecorder {
		req := map[string]any{"configSha": sha([]byte(primary)), "use": "capacity", "pools": map[string]int64{"vram": 24576},
			"models": map[string]map[string]int64{"a": {"vram": 1000}, "f": {"vram": vram}}}
		return call(m, "POST", "/api/manager/routing", "secret", req, nil)
	}
	if w := post(200); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "extra.yaml") {
		t.Fatalf("changed fragment model: %d %s", w.Code, w.Body)
	}
	if w := post(100); w.Code != http.StatusAccepted {
		t.Fatalf("unchanged fragment model: %d %s", w.Code, w.Body)
	}
	select {
	case <-reloads:
	case <-time.After(5 * time.Second):
		t.Fatal("configuration reload goroutine did not finish before temporary directory cleanup")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		tasks := m.queue.list()
		if len(tasks) == 1 && (tasks[0].State == TaskDone || tasks[0].State == TaskFailed || tasks[0].State == TaskCancelled) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("routing edit worker did not finish before temporary directory cleanup: %+v", tasks)
		}
		time.Sleep(time.Millisecond)
	}
	if err := m.queue.flushPersist(); err != nil {
		t.Fatal(err)
	}
}
