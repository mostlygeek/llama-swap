package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"golang.org/x/crypto/bcrypt"
)

// authFileCheckInterval is how often, at most, a request checks whether the
// file changed. It matches the config watcher's poll interval.
const authFileCheckInterval = 2 * time.Second

// hookAuthFile allows a request whose API key is listed in a YAML file of
// roles and keys, with that key's grants. The file is re-read when it
// changes, so keys can be added and revoked without a config reload.
//
// It is checked on the request path rather than by a watcher goroutine:
// hooks have no Close, and a config reload builds a new chain, so a goroutine
// would outlive its hook.
type hookAuthFile struct {
	path     string
	log      Logger
	interval time.Duration
	now      func() time.Time

	// mu is held by the one request checking the file; the others carry on
	// with the current state.
	mu        sync.Mutex
	nextCheck atomic.Int64 // UnixNano
	state     atomic.Pointer[authFileState]
}

// authFileState is one read of the file. When err is set the file is missing
// or invalid, and every key is refused until it is fixed: keeping the last
// good keys would keep a key the operator just revoked.
type authFileState struct {
	sum     [sha256.Size]byte // of the content read; zero when it couldn't be
	entries []authFileEntry
	err     error
}

func newHookAuthFile(s config.AuthHookSettings, log Logger) (authorizer, error) {
	settings := s.(*config.AuthAuthFileSettings)
	h := &hookAuthFile{
		path:     settings.Path,
		log:      log,
		interval: authFileCheckInterval,
		now:      time.Now,
	}
	st := readAuthFile(h.path, nil)
	if st.err != nil {
		return nil, st.err
	}
	log.Infof("loaded %d keys from %s", len(st.entries), h.path)
	h.state.Store(st)
	h.nextCheck.Store(h.now().Add(h.interval).UnixNano())
	return h, nil
}

func (h *hookAuthFile) Auth(r *http.Request, id *Identity) (Decision, error) {
	key, src := swaputil.ExtractAPIKeyWithSource(r)
	if key == "" {
		return Pass, nil
	}
	st := h.current()
	if st.err != nil {
		h.log.Debugf("refusing key: %v", st.err)
		return Deny, nil
	}
	match := -1
	for i := range st.entries {
		if matchEntry(st.entries[i], key) {
			match = i
		}
	}
	if match < 0 {
		return Deny, nil
	}
	e := st.entries[match]
	id.SetCredential(credentialFrom(src))
	id.SetSubject(e.name)
	id.Grants().Merge(e.grants)
	return Allow, nil
}

// matchEntry compares key against entry using the stored hash type.
// For bcrypt entries it uses bcrypt.CompareHashAndPassword; for sha256
// entries it falls back to constant-time SHA-256 comparison for
// backward compatibility.
func matchEntry(e authFileEntry, key string) bool {
	switch {
	case strings.HasPrefix(e.hash, "bcrypt:"):
		return bcrypt.CompareHashAndPassword([]byte(e.hash[len("bcrypt:"):]), []byte(key)) == nil
	case strings.HasPrefix(e.hash, "sha256:"):
		digest := sha256.Sum256([]byte(key))
		return subtle.ConstantTimeCompare(digest[:], e.sha256[:]) == 1
	default:
		return false
	}
}

// current returns the file's state, re-reading the file when the check
// interval has passed. The content decides whether it changed, not its size
// or modification time, which an edit can leave as they were.
func (h *hookAuthFile) current() *authFileState {
	now := h.now().UnixNano()
	if now < h.nextCheck.Load() || !h.mu.TryLock() {
		return h.state.Load()
	}
	defer h.mu.Unlock()
	prev := h.state.Load()
	if now < h.nextCheck.Load() {
		return prev
	}
	h.nextCheck.Store(now + int64(h.interval))

	next := readAuthFile(h.path, prev)
	if next == prev {
		return prev
	}
	h.state.Store(next)
	switch {
	case next.err == nil:
		h.log.Infof("reloaded %d keys from %s", len(next.entries), h.path)
	case prev.err == nil || prev.err.Error() != next.err.Error():
		h.log.Warnf("refusing every key until the file is fixed: %v", next.err)
	}
	return next
}

// readAuthFile reads and parses the file. It returns prev when the content
// is what prev was read from.
func readAuthFile(path string, prev *authFileState) *authFileState {
	data, err := os.ReadFile(path)
	if err != nil {
		return &authFileState{err: fmt.Errorf("auth file: %w", err)}
	}
	sum := sha256.Sum256(data)
	if prev != nil && prev.sum == sum {
		return prev
	}
	entries, err := parseAuthFile(data)
	if err != nil {
		return &authFileState{sum: sum, err: fmt.Errorf("auth file %s: %w", path, err)}
	}
	return &authFileState{sum: sum, entries: entries}
}
