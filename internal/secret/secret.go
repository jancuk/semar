// Package secret resolves secret references such as "env:NAME" to values.
package secret

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/jancuk/semar/internal/keychain"
)

// NoKeychainEnv disables OS keychain fallback when set to "1" or "true".
const NoKeychainEnv = "SEMAR_NO_KEYCHAIN"

// MaxEnvNameLen is the longest environment variable name that fits under the "env." keychain prefix
// within keychain.CheckName's 64-character limit.
const MaxEnvNameLen = 60

// KeychainKey returns the keychain entry name for an environment variable secret.
func KeychainKey(envName string) string { return "env." + envName }

var ErrUnsupported = errors.New("secret scheme is not supported yet")

type Resolver interface {
	Resolve(ctx context.Context, ref string) (string, error)
	// Loaded returns every value resolved so far, once each, in the order first resolved.
	Loaded() []string
}

// Env resolves "env:NAME" references from a lookup function with an optional keychain fallback.
// It is safe for concurrent use.
type Env struct {
	lookup func(string) (string, bool)
	store  keychain.Store

	mu     sync.Mutex
	loaded []string
}

func NewEnv(lookup func(string) (string, bool)) *Env {
	return &Env{lookup: lookup}
}

// NewEnvWithKeychain resolves "env:NAME" from lookup first, falling back to store under
// "env."+NAME when lookup returns unset or empty and SEMAR_NO_KEYCHAIN is not enabled.
func NewEnvWithKeychain(lookup func(string) (string, bool), store keychain.Store) *Env {
	return &Env{lookup: lookup, store: store}
}

// KeychainDisabled reports whether SEMAR_NO_KEYCHAIN is set to "1" or "true".
func KeychainDisabled(lookup func(string) (string, bool)) bool {
	if lookup == nil {
		return false
	}
	v, ok := lookup(NoKeychainEnv)
	if !ok {
		return false
	}
	v = strings.TrimSpace(v)
	return v == "1" || strings.EqualFold(v, "true")
}

// LookupWithKeychain resolves an environment variable name from lookup first, then from store
// under "env."+name unless SEMAR_NO_KEYCHAIN is enabled. source is "env" or "keychain" when ok is true.
func LookupWithKeychain(lookup func(string) (string, bool), store keychain.Store, name string) (value, source string, ok bool) {
	if name == "" {
		return "", "", false
	}
	if lookup != nil {
		if v, found := lookup(name); found && v != "" {
			return v, "env", true
		}
	}
	if store != nil && !KeychainDisabled(lookup) {
		if v, err := store.Get(KeychainKey(name)); err == nil && v != "" {
			return v, "keychain", true
		}
	}
	return "", "", false
}

// Resolve's errors name the reference and never hold a value.
func (e *Env) Resolve(ctx context.Context, ref string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("resolve %s: %w", ref, err)
	}
	scheme, name, ok := strings.Cut(ref, ":")
	if !ok {
		return "", fmt.Errorf("secret reference %q needs a scheme such as env:NAME", ref)
	}
	if scheme != "env" {
		return "", fmt.Errorf("secret reference %s: %w", ref, ErrUnsupported)
	}
	if name == "" {
		return "", fmt.Errorf("secret reference %s: the variable name is empty", ref)
	}
	v, _, found := LookupWithKeychain(e.lookup, e.store, name)
	if !found || v == "" {
		return "", fmt.Errorf("secret reference %s: the variable is not set or is empty", ref)
	}
	e.mu.Lock()
	if !slices.Contains(e.loaded, v) {
		e.loaded = append(e.loaded, v)
	}
	e.mu.Unlock()
	return v, nil
}

func (e *Env) Loaded() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string{}, e.loaded...)
}

var placeholder = regexp.MustCompile(`\{\{secret\.([^{}]*)\}\}`)

// maxQuoted bounds the configuration text an error quotes.
const maxQuoted = 40

// Expand replaces each {{secret.NAME}} in text with values[NAME]. Text that only looks like
// a placeholder, such as {{ secret.NAME }} or {{Secret.NAME}}, is refused instead of being
// sent as written. Its errors quote configuration text and never hold a value.
func Expand(text string, values map[string]string) (string, error) {
	if rest := placeholder.ReplaceAllString(text, ""); strings.Contains(rest, "{{") {
		_, stray, _ := strings.Cut(rest, "{{")
		stray = "{{" + stray
		if end := strings.Index(stray, "}}"); end >= 0 {
			stray = stray[:end+2]
		}
		if r := []rune(stray); len(r) > maxQuoted {
			stray = string(r[:maxQuoted]) + "..."
		}
		return "", fmt.Errorf("%s is not a placeholder: write {{secret.NAME}}, with that exact spelling and no spaces", stray)
	}
	var missing []string
	out := placeholder.ReplaceAllStringFunc(text, func(m string) string {
		v, ok := values[placeholder.FindStringSubmatch(m)[1]]
		if !ok {
			missing = append(missing, m)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("%s names no secret of the auth profile; the accepted form is {{secret.NAME}}", strings.Join(missing, ", "))
	}
	return out, nil
}
