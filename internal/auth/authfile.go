package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"
)

// The authFile format:
//
//	roles:
//	  - name: coder
//	    grants:
//	      - inference
//	      - model: "qwen**"
//	keys:
//	  - name: assistant
//	    key: sk-...
//	    roles: [coder]
//	    grants:
//	      - model: "openrouter/deepseek-*"
//	  - name: laptop
//	    key: sha256:9f86d081884c7d65...
//	    roles: [coder]
//	  - name: secure
//	    key: bcrypt:$2a$10$...
//	    roles: [coder]
//
// A key's grants are its own plus those of every role it lists. Grants only
// add, so a key can't have less than its roles.
//
// A key may be given as "sha256:" and its SHA-256 in hex instead of itself,
// so the file holds no key, or "bcrypt:" followed by a bcrypt hash for
// stronger protection. "plain:" or no prefix gives the key itself, which is
// hashed with bcrypt when the file is read, so a key that contains ":" is
// written as plain:<key>.
//
// Errors are logged, so they never quote what the file says, only where:
// an operator who pastes a key one line off, into roles or grants, must not
// find it in the log. Role and key names are the exception, once they are
// valid: they are labels, logged as the request's subject anyway.

type authFileDoc struct {
	Roles []authFileRole `yaml:"roles"`
	Keys  []authFileKey  `yaml:"keys"`
}

type authFileRole struct {
	Name   string     `yaml:"name"`
	Grants grant.List `yaml:"grants"`
}

type authFileKey struct {
	Name   string     `yaml:"name"`
	Key    string     `yaml:"key"`
	Roles  []string   `yaml:"roles"`
	Grants grant.List `yaml:"grants"`
}

// authFileEntry is one key of a parsed file with its roles' grants merged in.
// The key is stored as a bcrypt hash (default) or SHA-256 digest (sha256: prefix
// for backward compatibility). grants is compiled once per load and shared by
// every request the key allows, so it must not change.
type authFileEntry struct {
	name   string
	hash   string    // bcrypt hash or "sha256:" prefix + hex digest
	sha256 [sha256.Size]byte
	grants *grant.Bag
}

// unsetKeyDigests are what hashing an unset $KEY gives: nothing, or the line
// ending echo adds. None is a real key, and a line ending alone can be sent
// as a Basic password, so a sha256: key equal to one is refused.
var unsetKeyDigests = [...][sha256.Size]byte{
	sha256.Sum256(nil),
	sha256.Sum256([]byte("\n")),
	sha256.Sum256([]byte("\r\n")),
}

// parseAuthFileKey reads a key: "bcrypt:" with a bcrypt hash, "sha256:" and
// the key's SHA-256 in hex, or "plain:" or no prefix and the key itself.
// Returns the stored hash string (bcrypt or sha256 hex) and the SHA-256
// digest for backward compatibility. Its errors never quote the key, not
// even the part before ":", which may be part of a key.
func parseAuthFileKey(key string) (hash string, digest [sha256.Size]byte, err error) {
	hash = ""
	digest = [sha256.Size]byte{}
	algo, rest, found := strings.Cut(key, ":")
	switch {
	case !found:
		rest = key
	case algo == "sha256":
		b, dErr := hex.DecodeString(rest)
		if dErr != nil || len(b) != sha256.Size {
			return "", digest, errors.New(`after "sha256:" comes the key's SHA-256 in hex, 64 digits`)
		}
		copy(digest[:], b)
		if slices.Contains(unsetKeyDigests[:], digest) {
			return "", digest, errors.New("is the hash of an empty key or a line ending alone")
		}
		return "sha256:" + rest, digest, nil
	case algo == "bcrypt":
		if len(rest) < 24 {
			return "", digest, errors.New(`after "bcrypt:" must be a bcrypt hash starting with "$2"`)
		}
		return rest, digest, nil
	case algo != "plain":
		return "", digest, errors.New(`the part before ":" is not sha256 or plain; write a key that contains ":" as plain:<key> (bcrypt: hashes are also supported)`)
	}
	if err = config.ValidateAPIKey(rest); err != nil {
		return "", digest, err
	}
	h, hashErr := bcrypt.GenerateFromPassword([]byte(rest), bcrypt.DefaultCost)
	if hashErr != nil {
		return "", digest, fmt.Errorf("bcrypt hash: %w", hashErr)
	}
	return "bcrypt:" + string(h), sha256.Sum256([]byte(rest)), nil
}

// authFileName limits role and key names to what is safe in logs, metrics
// labels and UI filters.
var authFileName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// parseAuthFile decodes and checks a whole file. Any problem makes the whole
// file invalid, so a mistake never leaves some keys with the wrong grants.
func parseAuthFile(data []byte) ([]authFileEntry, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var doc authFileDoc
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("file is empty; use `keys: []` for a file with no keys")
		}
		return nil, yamlDecodeError(err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("file must hold a single YAML document")
	}

	roles := make(map[string][]grant.Grant, len(doc.Roles))
	for i, r := range doc.Roles {
		if err := checkAuthFileName(r.Name, roles); err != nil {
			return nil, fmt.Errorf("roles[%d]: %w", i, err)
		}
		if len(r.Grants) == 0 {
			return nil, fmt.Errorf("roles[%d] (%s): grants: at least one grant is required", i, r.Name)
		}
		roles[r.Name] = r.Grants
	}

	entries := make([]authFileEntry, 0, len(doc.Keys))
	names := make(map[string]struct{}, len(doc.Keys))
	// keyOwner tracks a canonical key identifier to detect duplicates.
	// For sha256: and plain entries the identifier is the 64-char hex of
	// the SHA-256 digest, so "sha256:<h>" and "plain:k" where sha256(k)=h
	// collide.  bcrypt: entries use their full hash string as the key.
	keyOwner := make(map[string]string, len(doc.Keys))
	for i, k := range doc.Keys {
		if err := checkAuthFileName(k.Name, names); err != nil {
			return nil, fmt.Errorf("keys[%d]: %w", i, err)
		}
		hash, digest, pErr := parseAuthFileKey(k.Key)
		if pErr != nil {
			return nil, fmt.Errorf("keys[%d] (%s): key: %w", i, k.Name, pErr)
		}
		// Build the duplicate-check key: for sha256: entries use the hex
		// in lowercase so "sha256:AaBb..." and "sha256:aabb..." collide;
		// for plain entries use the hex of their SHA-256 digest so
		// "sha256:<h>" and "plain:k" where sha256(k)=h collide.
		// bcrypt: entries use their full hash string as the key (bcrypt
		// hashes cannot be reversed to compare against plain/sha256 keys).
		dupKey := hex.EncodeToString(digest[:])
		if strings.HasPrefix(hash, "sha256:") {
			dupKey = strings.ToLower(hash[len("sha256:"):])
		} else if strings.HasPrefix(hash, "bcrypt:") {
			// Already set to hex.EncodeToString(digest[:]) above;
			// do NOT override with the bcrypt hash because two
			// plain keys with the same value produce different
			// bcrypt hashes (different salt) but the same SHA-256.
		}
		if other, dup := keyOwner[dupKey]; dup {
			return nil, fmt.Errorf("keys[%d] (%s): key: same key as %q; a key can be listed only once", i, k.Name, other)
		}
		keyOwner[dupKey] = k.Name

		grants := append([]grant.Grant(nil), k.Grants...)
		for j, role := range k.Roles {
			rg, ok := roles[role]
			if !ok {
				return nil, fmt.Errorf("keys[%d] (%s): roles[%d]: unknown role, defined roles are: %s", i, k.Name, j, roleNames(roles))
			}
			grants = append(grants, rg...)
		}
		if len(grants) == 0 {
			return nil, fmt.Errorf("keys[%d] (%s): no grants; list roles, grants or both", i, k.Name)
		}
		names[k.Name] = struct{}{}
		bag := &grant.Bag{}
		for _, g := range grants {
			bag.Set(g)
		}
		entries = append(entries, authFileEntry{name: k.Name, hash: hash, sha256: digest, grants: bag})
	}
	return entries, nil
}

func roleNames(roles map[string][]grant.Grant) string {
	if len(roles) == 0 {
		return "none"
	}
	names := make([]string, 0, len(roles))
	for name := range roles {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

var (
	yamlUnknownField = regexp.MustCompile(`^line (\d+): field .* not found in type (\S+)$`)
	yamlWrongType    = regexp.MustCompile(`^line (\d+): cannot unmarshal (\S+)(?: .*)? into (\S+)$`)
	yamlDuplicateKey = regexp.MustCompile(`^line (\d+): mapping key .* already defined at line (\d+)$`)
	yamlLine         = regexp.MustCompile(`^line (\d+):`)
	yamlQuoted       = regexp.MustCompile("`[^`]*`|'[^']*'|\"[^\"]*\"")
)

// authFileFields lists each file type's fields by its Go type name, as
// yaml.v3 names it in "field x not found in type auth.authFileKey".
var authFileFields = func() map[string]string {
	m := map[string]string{}
	for _, v := range []any{authFileDoc{}, authFileRole{}, authFileKey{}} {
		t := reflect.TypeOf(v)
		names := make([]string, 0, t.NumField())
		for i := 0; i < t.NumField(); i++ {
			names = append(names, t.Field(i).Tag.Get("yaml"))
		}
		m[t.String()] = strings.Join(names, ", ")
	}
	return m
}()

// yamlDecodeError rewrites a decode error so it names no value from the file:
// yaml.v3 quotes values and unknown field names in its messages.
func yamlDecodeError(err error) error {
	var ge grant.ListError
	if errors.As(err, &ge) {
		return err
	}
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		// A syntax error. These name characters, not values, but drop
		// anything quoted in case.
		return errors.New(yamlQuoted.ReplaceAllString(err.Error(), "<value>"))
	}
	msgs := make([]string, 0, len(te.Errors))
	for _, e := range te.Errors {
		if m := yamlUnknownField.FindStringSubmatch(e); m != nil {
			msgs = append(msgs, fmt.Sprintf("line %s: unknown field, valid fields are: %s", m[1], authFileFields[m[2]]))
		} else if m := yamlWrongType.FindStringSubmatch(e); m != nil {
			msgs = append(msgs, fmt.Sprintf("line %s: cannot unmarshal %s into %s", m[1], m[2], m[3]))
		} else if m := yamlDuplicateKey.FindStringSubmatch(e); m != nil {
			msgs = append(msgs, fmt.Sprintf("line %s: field already set at line %s", m[1], m[2]))
		} else if m := yamlLine.FindStringSubmatch(e); m != nil {
			msgs = append(msgs, fmt.Sprintf("line %s: invalid value", m[1]))
		} else {
			msgs = append(msgs, "invalid value")
		}
	}
	return errors.New(strings.Join(msgs, "; "))
}

func checkAuthFileName[V any](name string, seen map[string]V) error {
	if name == "" {
		return errors.New("name is required")
	}
	if !authFileName.MatchString(name) {
		return errors.New("name may only use letters, digits, '.', '_' and '-'")
	}
	if _, dup := seen[name]; dup {
		return fmt.Errorf("name %q is used more than once", name)
	}
	return nil
}
