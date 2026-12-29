package secrets

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

var (
	// ErrModelKeyForbidden is returned whenever a caller attempts to resolve or
	// pass doro's own model provider API key (by reserved env var name or by
	// matching a known model key literal) into a child process.
	ErrModelKeyForbidden = errors.New("secrets: model provider API keys cannot be passed to child processes")

	// ErrSecretInputUnavailable is returned when protected secret input (e.g.
	// user.ask({secret:true})) is requested on a non-interactive surface (ACP,
	// -p, run, or non-TTY) rather than falling back to echoed plaintext.
	ErrSecretInputUnavailable = errors.New("secrets: protected secret input is unavailable in this environment")

	// ErrSecretTooShort is returned when a caller attempts to inject a secret
	// shorter than MinRedactSecretLen into a subprocess via secretEnv, because
	// values below the redaction length floor cannot be safely scrubbed from
	// subprocess outputs without corrupting ordinary text.
	ErrSecretTooShort = errors.New("secrets: secret value is shorter than minimum redaction length and cannot be safely injected into subprocesses")
)

var vaultFallbackCounter atomic.Uint64

const redactedHandleString = "[REDACTED_SECRET]"

// SecretHandle is an opaque, serializable reference to an in-memory secret
// stored in a per-window Vault. It never carries or serializes plaintext.
type SecretHandle struct {
	ID    string
	Label string
}

type secretHandleJSON struct {
	Marker bool   `json:"__doro_secret"`
	ID     string `json:"id"`
	Label  string `json:"label"`
}

// MarshalJSON encodes h as {"__doro_secret":true,"id":...,"label":...}.
// Plaintext values are never present on SecretHandle and can never be marshaled.
func (h SecretHandle) MarshalJSON() ([]byte, error) {
	return json.Marshal(secretHandleJSON{
		Marker: true,
		ID:     h.ID,
		Label:  h.Label,
	})
}

// UnmarshalJSON decodes a SecretHandle from its JSON marker representation.
func (h *SecretHandle) UnmarshalJSON(data []byte) error {
	var wire struct {
		Marker *bool  `json:"__doro_secret"`
		ID     string `json:"id"`
		Label  string `json:"label"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Marker != nil && !*wire.Marker {
		return errors.New("secrets: invalid secret handle marker")
	}
	h.ID = wire.ID
	h.Label = wire.Label
	return nil
}

// String always returns "[REDACTED_SECRET]" so accidental formatting or logging
// never exposes secret metadata or values.
func (h SecretHandle) String() string {
	return redactedHandleString
}

// GoString formats the non-secret handle identifiers for debugging.
func (h SecretHandle) GoString() string {
	return fmt.Sprintf("secrets.SecretHandle{ID:%q, Label:%q}", h.ID, h.Label)
}

// IsZero reports whether h is an uninitialized handle.
func (h SecretHandle) IsZero() bool {
	return h.ID == ""
}

// ToMap returns the plain map form exposed to JS bridges.
func (h SecretHandle) ToMap() map[string]any {
	return map[string]any{
		"__doro_secret": true,
		"id":            h.ID,
		"label":         h.Label,
	}
}

type vaultEntry struct {
	id    string
	label string
	value []byte // explicitly zeroed on Close() or overwrite
}

// Vault holds per-window developer secrets in memory only. Entries are never
// serialized to archives, history, or JS plaintext, and doro's own model
// provider API keys are strictly forbidden from ever being stored or resolved
// for subprocesses.
type Vault struct {
	mu            sync.RWMutex
	scrubber      *SecretScrubber
	instanceID    string
	nextID        uint64
	entries       map[string]*vaultEntry
	byEnvName     map[string]string   // exact env var name -> handle ID
	byEnvNameFold map[string]string   // uppercased env var name -> handle ID (Windows lookup)
	modelKeys     map[string]struct{} // known model API key literals (>= MinRedactSecretLen)
	modelKeyNames map[string]struct{} // uppercased env var names observed carrying a model key
	forbiddenIDs  map[string]struct{} // handle IDs rejected due to matching a model key
	closed        bool
}

func newVaultInstanceID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("v%d", vaultFallbackCounter.Add(1))
}

// NewVault constructs an empty per-window Vault linked to scrubber.
// If scrubber is nil, a fresh SecretScrubber is allocated.
func NewVault(scrubber *SecretScrubber) *Vault {
	if scrubber == nil {
		scrubber = NewSecretScrubber()
	}
	return &Vault{
		scrubber:      scrubber,
		instanceID:    newVaultInstanceID(),
		entries:       make(map[string]*vaultEntry),
		byEnvName:     make(map[string]string),
		byEnvNameFold: make(map[string]string),
		modelKeys:     make(map[string]struct{}),
		modelKeyNames: make(map[string]struct{}),
		forbiddenIDs:  make(map[string]struct{}),
	}
}

// Scrubber returns the SecretScrubber associated with v (nil if v is nil).
func (v *Vault) Scrubber() *SecretScrubber {
	if v == nil {
		return nil
	}
	return v.scrubber
}

// RegisterModelKey records one or more doro model provider API key literals
// (for example, loaded from config.json rather than process env) so they are
// always redacted by the scrubber and strictly refused by ResolveForSubprocess
// even if aliased under a different env var name or label.
func (v *Vault) RegisterModelKey(values ...string) {
	if v == nil || len(values) == 0 {
		return
	}
	v.mu.Lock()
	for _, raw := range values {
		if v.scrubber != nil {
			v.scrubber.RegisterValue(raw)
		}
		if !v.closed {
			v.recordModelKeyLocked(raw)
		}
	}
	v.mu.Unlock()
}

// SeedFromEnv inspects environ and returns cleanEnv with BOTH ClassModelKey
// and ClassDevSecret entries stripped (along with any non-internal entry whose
// value matches a known secret). ClassDevSecret entries are stored in v and
// registered (raw + escaped variants) in v's scrubber; their sorted,
// deduplicated names are returned in hiddenNames.
//
// Model keys (ClassModelKey, plus any alias env var carrying a known model key
// literal) are registered in the scrubber for redaction and stripped from
// cleanEnv, but are NEVER stored in the Vault or listed in hiddenNames.
func (v *Vault) SeedFromEnv(environ []string, extraSecretNames []string) (cleanEnv []string, hiddenNames []string) {
	cleanEnv = make([]string, 0, len(environ))
	if len(environ) == 0 {
		return cleanEnv, nil
	}

	if v == nil {
		for _, entry := range environ {
			k, val, ok := strings.Cut(entry, "=")
			if !ok {
				cleanEnv = append(cleanEnv, entry)
				continue
			}
			if ClassifyEnvVar(k, val, extraSecretNames) == ClassNone {
				cleanEnv = append(cleanEnv, entry)
			}
		}
		return cleanEnv, nil
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	// Pass 1: discover all reserved model provider keys first so any alias env
	// var carrying the same model key value is also blocked in Pass 2.
	for _, entry := range environ {
		k, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if IsSecretEnvVar(k) {
			if v.scrubber != nil {
				v.scrubber.RegisterValue(val)
			}
			if !v.closed {
				v.recordModelKeyLocked(val)
				v.modelKeyNames[strings.ToUpper(strings.TrimSpace(k))] = struct{}{}
			}
		}
	}

	hiddenSet := make(map[string]struct{})
	for _, entry := range environ {
		k, val, ok := strings.Cut(entry, "=")
		if !ok {
			cleanEnv = append(cleanEnv, entry)
			continue
		}
		if IsSecretEnvVar(k) {
			// Stripped in Pass 1; never stored in Vault.
			continue
		}
		if IsProtectedInternalEnvVar(k) {
			cleanEnv = append(cleanEnv, entry)
			continue
		}
		// Reject env vars aliasing a known model API key value under a
		// non-reserved name: strip from cleanEnv and block resolution.
		if v.isModelKeyValueLocked(val) {
			if !v.closed {
				v.modelKeyNames[strings.ToUpper(strings.TrimSpace(k))] = struct{}{}
			}
			continue
		}

		class := ClassifyEnvVar(k, val, extraSecretNames)
		switch class {
		case ClassModelKey:
			continue
		case ClassDevSecret:
			if v.scrubber != nil {
				v.scrubber.RegisterValue(val)
			}
			if !v.closed {
				hiddenSet[k] = struct{}{}
				if val != "" {
					v.storeEnvSecretLocked(k, val)
				}
			}
		default:
			if v.scrubber != nil && v.scrubber.MatchesValue(val) {
				// Preserve ScrubEnv parity for previously registered secret literals.
				continue
			}
			cleanEnv = append(cleanEnv, entry)
		}
	}

	if len(hiddenSet) > 0 {
		hiddenNames = make([]string, 0, len(hiddenSet))
		for name := range hiddenSet {
			hiddenNames = append(hiddenNames, name)
		}
		slices.Sort(hiddenNames)
	}
	return cleanEnv, hiddenNames
}

func (v *Vault) storeEnvSecretLocked(envName, val string) SecretHandle {
	upper := strings.ToUpper(envName)
	var existingID string
	if id, ok := v.byEnvName[envName]; ok {
		existingID = id
	} else if runtime.GOOS == "windows" {
		if id, ok := v.byEnvNameFold[upper]; ok {
			existingID = id
		}
	}
	if existingID != "" {
		if ent, ok := v.entries[existingID]; ok {
			clear(ent.value)
			ent.value = []byte(val)
			ent.label = envName
			v.byEnvName[envName] = existingID
			v.byEnvNameFold[upper] = existingID
			return SecretHandle{ID: existingID, Label: envName}
		}
	}
	id := v.allocIDLocked()
	v.entries[id] = &vaultEntry{
		id:    id,
		label: envName,
		value: []byte(val),
	}
	v.byEnvName[envName] = id
	v.byEnvNameFold[upper] = id
	return SecretHandle{ID: id, Label: envName}
}

// Put stores a secret obtained from a protected input channel (such as
// user.ask({secret:true})) in memory and registers its raw and escaped
// variants in v's scrubber.
//
// If label names a reserved model API key or value matches a known model key,
// the plaintext value is NOT stored in the Vault and resolving the returned
// handle fails with ErrModelKeyForbidden.
func (v *Vault) Put(label, value string) SecretHandle {
	if v == nil {
		return SecretHandle{}
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.scrubber != nil {
		v.scrubber.RegisterValue(value)
	}
	if v.closed {
		return SecretHandle{}
	}
	cleanLabel := strings.TrimSpace(label)
	if IsSecretEnvVar(cleanLabel) || v.isModelKeyNameLocked(cleanLabel) || v.isModelKeyValueLocked(value) {
		if IsSecretEnvVar(cleanLabel) {
			v.recordModelKeyLocked(value)
		}
		id := v.allocIDLocked()
		v.forbiddenIDs[id] = struct{}{}
		return SecretHandle{ID: id, Label: cleanLabel}
	}
	id := v.allocIDLocked()
	v.entries[id] = &vaultEntry{
		id:    id,
		label: cleanLabel,
		value: []byte(value),
	}
	return SecretHandle{ID: id, Label: cleanLabel}
}

// ResolveForSubprocess resolves either an opaque SecretHandle ID (e.g. "sec_1")
// or a seeded ClassDevSecret env var name for a single authorized subprocess
// invocation.
//
// Returns ErrModelKeyForbidden if ref names a reserved model key, an env var
// that aliased a model key, or a handle whose value matches a registered model
// key.
func (v *Vault) ResolveForSubprocess(ref string) (value string, ok bool, err error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", false, nil
	}
	if IsSecretEnvVar(ref) {
		return "", false, ErrModelKeyForbidden
	}
	if v == nil {
		return "", false, nil
	}

	v.mu.RLock()
	defer v.mu.RUnlock()

	if v.closed {
		return "", false, nil
	}
	if _, forbidden := v.forbiddenIDs[ref]; forbidden {
		return "", false, ErrModelKeyForbidden
	}
	if _, forbiddenName := v.modelKeyNames[strings.ToUpper(ref)]; forbiddenName {
		return "", false, ErrModelKeyForbidden
	}

	ent := v.entries[ref]
	if ent == nil {
		if id, found := v.byEnvName[ref]; found {
			ent = v.entries[id]
		} else if runtime.GOOS == "windows" {
			if id, found := v.byEnvNameFold[strings.ToUpper(ref)]; found {
				ent = v.entries[id]
			}
		}
	}
	if ent == nil {
		return "", false, nil
	}
	val := string(ent.value)
	if IsSecretEnvVar(ent.label) || v.isModelKeyValueLocked(val) {
		return "", false, ErrModelKeyForbidden
	}
	if len(strings.TrimSpace(val)) < MinRedactSecretLen {
		return "", false, fmt.Errorf("%w (%d bytes minimum)", ErrSecretTooShort, MinRedactSecretLen)
	}
	return val, true, nil
}

// HasHandle reports whether id corresponds to an active, resolvable secret
// stored in v. Returns false for closed vaults, unknown IDs, values too short
// to be safely redacted, or handles blocked due to model-key matching.
func (v *Vault) HasHandle(id string) bool {
	if v == nil || id == "" {
		return false
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed {
		return false
	}
	ent, ok := v.entries[id]
	if !ok || ent == nil {
		return false
	}
	val := string(ent.value)
	if IsSecretEnvVar(ent.label) || v.isModelKeyNameLocked(ent.label) || v.isModelKeyValueLocked(val) {
		return false
	}
	if len(strings.TrimSpace(val)) < MinRedactSecretLen {
		return false
	}
	return true
}

// Len returns the number of active secret entries currently stored in v.
func (v *Vault) Len() int {
	if v == nil {
		return 0
	}
	v.mu.RLock()
	n := len(v.entries)
	v.mu.RUnlock()
	return n
}

// Close zeroes all stored secret byte buffers in place and drops every
// reference held by v. Close is idempotent and safe for concurrent callers.
func (v *Vault) Close() {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, ent := range v.entries {
		if ent != nil {
			clear(ent.value)
			ent.value = nil
		}
	}
	clear(v.entries)
	v.entries = nil
	clear(v.byEnvName)
	v.byEnvName = nil
	clear(v.byEnvNameFold)
	v.byEnvNameFold = nil
	clear(v.modelKeys)
	v.modelKeys = nil
	clear(v.modelKeyNames)
	v.modelKeyNames = nil
	clear(v.forbiddenIDs)
	v.forbiddenIDs = nil
	v.closed = true
}

func (v *Vault) allocIDLocked() string {
	v.nextID++
	if v.instanceID == "" {
		v.instanceID = newVaultInstanceID()
	}
	return fmt.Sprintf("sec_%s_%d", v.instanceID, v.nextID)
}

func (v *Vault) recordModelKeyLocked(raw string) {
	for _, variant := range escapedVariants(raw) {
		v.modelKeys[variant] = struct{}{}
	}
}

func (v *Vault) isModelKeyNameLocked(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return false
	}
	_, ok := v.modelKeyNames[upper]
	return ok
}

func (v *Vault) isModelKeyValueLocked(val string) bool {
	trimmed := strings.TrimSpace(val)
	if len(trimmed) < MinRedactSecretLen || len(v.modelKeys) == 0 {
		return false
	}
	if _, exact := v.modelKeys[trimmed]; exact {
		return true
	}
	for mk := range v.modelKeys {
		if strings.Contains(trimmed, mk) || strings.Contains(val, mk) {
			return true
		}
	}
	return false
}
