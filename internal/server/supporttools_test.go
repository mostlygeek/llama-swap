package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/mcpserver"
	"github.com/mostlygeek/llama-swap/internal/mcptools"
)

func TestSupportProvider_ManagerTasksRequireCredentialAndRedactPaths(t *testing.T) {
	manager := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Manager-Key") != "secret-manager-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "http://llama-swap/api/manager/tasks" && r.URL.Path != "/api/manager/tasks" {
			t.Errorf("unexpected manager path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"task-1","kind":"download","state":"running","bytesDone":12,"bytesTotal":20,"path":"/private/model.gguf","error":"secret-manager-key","apiKey":"secret-api-key","token":"secret-token","headers":{"Authorization":"Bearer secret-header"}}]`))
	})
	p := newSupportProvider(&Server{manager: manager})

	unauthorized, err := p.Call(context.Background(), "model_manager_tasks", nil)
	if err != nil || !unauthorized.IsError || strings.Contains(unauthorized.Content, "secret-manager-key") {
		t.Fatalf("without session credential result = %+v, error %v", unauthorized, err)
	}

	ctx := context.WithValue(context.Background(), managerKeyContext{}, "secret-manager-key")
	result, err := p.Call(ctx, "model_manager_tasks", nil)
	if err != nil || result.IsError {
		t.Fatalf("authorized result = %+v, error %v", result, err)
	}
	for _, secret := range []string{"/private", "secret-manager-key", "secret-api-key", "secret-token", "secret-header", "Authorization", "error"} {
		if strings.Contains(result.Content, secret) {
			t.Fatalf("sensitive task details leaked (%s): %s", secret, result.Content)
		}
	}
	var got []map[string]any
	if err := json.Unmarshal([]byte(result.Content), &got); err != nil || len(got) != 1 || got[0]["state"] != "running" {
		t.Fatalf("safe task summary = %s, error %v", result.Content, err)
	}
}

func TestAPIMCP_ForwardsManagerSessionOnlyToReadTool(t *testing.T) {
	manager := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Manager-Key") != "manager-secret" {
			t.Error("Model Manager session was not forwarded to the protected endpoint")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`[{"id":"t1","kind":"download","state":"done","path":"/secret.gguf"}]`))
	})
	s := newMCPServer()
	s.manager = manager
	s.tools, _ = mcptools.New(newSupportProvider(s))
	req := mcpRequest(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"support__model_manager_tasks","arguments":{}}}`, mcpserver.ProtocolVersion, "tools/call", "support__model_manager_tasks")
	req.Header.Set("X-Manager-Key", "manager-secret")
	w := httptest.NewRecorder()
	s.handleAPIMCP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "manager-secret") || strings.Contains(w.Body.String(), "/secret.gguf") || !strings.Contains(w.Body.String(), "download") {
		t.Fatalf("unsafe or missing manager task summary: %s", w.Body.String())
	}
}

func TestSupportProvider_ToolsAreReadOnly(t *testing.T) {
	tools, err := newSupportProvider(&Server{}).Tools(context.Background())
	if err != nil || len(tools) != 5 {
		t.Fatalf("tools = %v, error %v", tools, err)
	}
	for _, tool := range tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
			t.Errorf("tool %s is not marked read-only and idempotent", tool.Name)
		}
	}
}

func TestCuratePlacement_RemovesRequestDataAndFullPaths(t *testing.T) {
	got := curatePlacement(map[string]any{
		"models":    []any{map[string]any{"model": "/srv/models/qwen.gguf", "state": "queued", "reason": "waiting for /srv/models/qwen.gguf", "request": "private prompt"}},
		"instances": []any{map[string]any{"model": "/srv/models/qwen.gguf", "state": "ready", "gpus": []any{"GPU-1"}, "active": 1, "slots": 2, "path": "/srv/models/qwen.gguf"}},
		"requests":  []any{map[string]any{"model": "/srv/models/qwen.gguf", "state": "queued", "reason": "waiting for /srv/models/qwen.gguf", "headers": map[string]any{"Authorization": "secret"}, "request": "private prompt"}},
	})
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, forbidden := range []string{"/srv/models", "private prompt", "Authorization", "secret"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("placement output leaked %q: %s", forbidden, text)
		}
	}
	if !strings.Contains(text, "qwen.gguf") || !strings.Contains(text, "[path]") {
		t.Fatalf("model summary/path redaction missing: %s", text)
	}
}
