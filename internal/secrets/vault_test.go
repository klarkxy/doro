package secrets

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestVaultSeedFromEnvSeparatesModelKeysAndDevSecrets(t *testing.T) {
	const (
		modelKey   = "sk-model-supersecret-9999"
		ghToken    = "ghp_syntheticDevToken12345"
		dbURL      = "postgres://app:SynthDbPass99@db.local:5432/app"
		corpSecret = `corp/val+with"quotes&amp`
		valSecret  = "AIzaSySyntheticInlineKey99"
	)
	environ := []string{
		"PATH=/usr/bin",
		"HOME=/home/dev",
		"DORO_NESTED=1",
		"DORO_NESTING_DEPTH=1",
		"OPENAI_API_KEY=" + modelKey,
		"DORO_API_KEY=short",
		"ALIASED_MODEL_COPY=" + modelKey,
		"GITHUB_TOKEN=" + ghToken,
		"DATABASE_URL=" + dbURL,
		"CORP_CUSTOM_CRED=" + corpSecret,
		"UNNAMED_KEY_HOLDER=" + valSecret,
		"EMPTY_TOKEN=",
	}

	scrubber := NewSecretScrubber()
	vault := NewVault(scrubber)
	cleanEnv, hidden := vault.SeedFromEnv(environ, []string{"CORP_CUSTOM_CRED"})

	// Verify cleanEnv keeps only ordinary + internal vars.
	wantClean := []string{
		"PATH=/usr/bin",
		"HOME=/home/dev",
		"DORO_NESTED=1",
		"DORO_NESTING_DEPTH=1",
	}
	if !slices.Equal(cleanEnv, wantClean) {
		t.Fatalf("cleanEnv = %v, want %v", cleanEnv, wantClean)
	}

	// Verify hiddenNames contains ONLY ClassDevSecret entries (NEVER model keys or aliases).
	wantHidden := []string{
		"CORP_CUSTOM_CRED",
		"DATABASE_URL",
		"EMPTY_TOKEN",
		"GITHUB_TOKEN",
		"UNNAMED_KEY_HOLDER",
	}
	if !slices.Equal(hidden, wantHidden) {
		t.Fatalf("hiddenNames = %v, want %v", hidden, wantHidden)
	}

	// Model keys and aliases MUST return ErrModelKeyForbidden.
	for _, ref := range []string{"OPENAI_API_KEY", "openai_api_key", "DORO_API_KEY", "ANTHROPIC_API_KEY", "ALIASED_MODEL_COPY"} {
		val, ok, err := vault.ResolveForSubprocess(ref)
		if !errors.Is(err, ErrModelKeyForbidden) || ok || val != "" {
			t.Errorf("ResolveForSubprocess(%q) = (%q, %v, %v), want ErrModelKeyForbidden", ref, val, ok, err)
		}
	}

	// Dev secrets resolve cleanly for authorized subprocesses.
	for name, want := range map[string]string{
		"GITHUB_TOKEN":       ghToken,
		"DATABASE_URL":       dbURL,
		"CORP_CUSTOM_CRED":   corpSecret,
		"UNNAMED_KEY_HOLDER": valSecret,
	} {
		got, ok, err := vault.ResolveForSubprocess(name)
		if err != nil || !ok || got != want {
			t.Errorf("ResolveForSubprocess(%q) = (%q, %v, %v), want (%q, true, nil)", name, got, ok, err, want)
		}
	}

	// Empty token is stripped from cleanEnv without creating a bogus entry.
	if val, ok, err := vault.ResolveForSubprocess("EMPTY_TOKEN"); err != nil || ok || val != "" {
		t.Errorf("ResolveForSubprocess(EMPTY_TOKEN) = (%q, %v, %v), want empty/false/nil", val, ok, err)
	}

	// Both model keys and dev secrets (including JSON/URL-escaped forms) are registered in scrubber.
	for _, sample := range []string{
		"leaked " + modelKey,
		"leaked " + ghToken,
		"leaked SynthDbPass99",
		`{"c":"corp/val+with\"quotes\u0026amp"}`,
		`{"c":"corp/val+with\"quotes&amp"}`,
		"q=corp%2Fval%2Bwith%22quotes%26amp",
	} {
		redacted := scrubber.RedactOverlapping(sample)
		if !strings.Contains(redacted, SecretMask) || strings.Contains(redacted, "quotes") || strings.Contains(redacted, "SynthDbPass99") || strings.Contains(redacted, "supersecret") {
			t.Errorf("scrubber failed on %q -> %q", sample, redacted)
		}
	}
}

func TestVaultPutHandleMarshalingAndModelKeyRejection(t *testing.T) {
	const configModelKey = "sk-config-model-secret-4242"
	const deployToken = `deploy-tok-"special"&123`

	scrubber := NewSecretScrubber()
	vault := NewVault(scrubber)
	vault.RegisterModelKey(configModelKey)

	h := vault.Put("DEPLOY_TOKEN", deployToken)
	if h.IsZero() || !strings.HasPrefix(h.ID, "sec_") || h.Label != "DEPLOY_TOKEN" {
		t.Fatalf("unexpected handle: %#v", h)
	}
	if !vault.HasHandle(h.ID) {
		t.Fatalf("HasHandle(%q) = false, want true", h.ID)
	}

	// SecretHandle JSON serialization MUST emit {__doro_secret:true, id, label} and NEVER value.
	rawJSON, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("json.Marshal(handle): %v", err)
	}
	if strings.Contains(string(rawJSON), deployToken) || strings.Contains(string(rawJSON), "special") {
		t.Fatalf("marshaled SecretHandle leaked secret value: %s", rawJSON)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("unmarshal handle JSON: %v", err)
	}
	if decoded["__doro_secret"] != true || decoded["id"] != h.ID || decoded["label"] != "DEPLOY_TOKEN" || len(decoded) != 3 {
		t.Fatalf("unexpected handle JSON shape: %s", rawJSON)
	}
	var roundTrip SecretHandle
	if err := json.Unmarshal(rawJSON, &roundTrip); err != nil || roundTrip != h {
		t.Fatalf("round-trip handle mismatch: got %#v err=%v", roundTrip, err)
	}
	if h.String() != "[REDACTED_SECRET]" || fmt.Sprint(h) != "[REDACTED_SECRET]" {
		t.Fatalf("String() = %q, want [REDACTED_SECRET]", h.String())
	}

	// Resolve by handle ID works.
	got, ok, err := vault.ResolveForSubprocess(h.ID)
	if err != nil || !ok || got != deployToken {
		t.Fatalf("ResolveForSubprocess(%q) = (%q, %v, %v)", h.ID, got, ok, err)
	}

	// Attempting to smuggle a registered model key via Put MUST be refused on resolution,
	// and the plaintext must NOT be retained as an active handle.
	hBadVal := vault.Put("SNEAKY_LABEL", configModelKey)
	if vault.HasHandle(hBadVal.ID) {
		t.Fatalf("model-key value should not be active in vault")
	}
	if val, ok, err := vault.ResolveForSubprocess(hBadVal.ID); !errors.Is(err, ErrModelKeyForbidden) || ok || val != "" {
		t.Fatalf("ResolveForSubprocess(smuggled model key) = (%q, %v, %v), want ErrModelKeyForbidden", val, ok, err)
	}

	// Attempting to Put under a reserved model key label is also forbidden.
	hBadName := vault.Put("ANTHROPIC_API_KEY", "sk-ant-another-secret-8888")
	if vault.HasHandle(hBadName.ID) {
		t.Fatalf("reserved model key name should not be active in vault")
	}
	if val, ok, err := vault.ResolveForSubprocess(hBadName.ID); !errors.Is(err, ErrModelKeyForbidden) || ok || val != "" {
		t.Fatalf("ResolveForSubprocess(reserved label handle) = (%q, %v, %v), want ErrModelKeyForbidden", val, ok, err)
	}

	// Even if Put happened BEFORE RegisterModelKey, ResolveForSubprocess catches it!
	const lateModelKey = "sk-late-registered-model-key"
	hLate := vault.Put("LATE_ALIAS", lateModelKey)
	vault.RegisterModelKey(lateModelKey)
	if vault.HasHandle(hLate.ID) {
		t.Fatalf("HasHandle(%q) should be false once value is registered as model key", hLate.ID)
	}
	if val, ok, err := vault.ResolveForSubprocess(hLate.ID); !errors.Is(err, ErrModelKeyForbidden) || ok || val != "" {
		t.Fatalf("ResolveForSubprocess(late model key) = (%q, %v, %v), want ErrModelKeyForbidden", val, ok, err)
	}
}

func TestVaultBlocksCompositeModelKeyEmbeddingsAndAliasedLabels(t *testing.T) {
	const modelKey = `sk-composite-"key"&12345`
	vault := NewVault(nil)
	defer vault.Close()

	cleanEnv, hidden := vault.SeedFromEnv([]string{
		"PATH=/usr/bin",
		"OPENAI_API_KEY=" + modelKey,
		"AUTH_HEADER=Bearer " + modelKey,
		`JSON_EMBED={"token":"sk-composite-\"key\"&12345"}`,
		"URL_EMBED=https://api.example.com?k=sk-composite-%22key%22%2612345",
		"GITHUB_TOKEN=ghp_ordinaryDevToken9988",
	}, nil)

	if !slices.Equal(cleanEnv, []string{"PATH=/usr/bin"}) {
		t.Fatalf("cleanEnv leaked composite model key: %v", cleanEnv)
	}
	if !slices.Equal(hidden, []string{"GITHUB_TOKEN"}) {
		t.Fatalf("composite model key envs must not appear in hidden dev secrets: %v", hidden)
	}
	for _, ref := range []string{"AUTH_HEADER", "JSON_EMBED", "URL_EMBED"} {
		if val, ok, err := vault.ResolveForSubprocess(ref); !errors.Is(err, ErrModelKeyForbidden) || ok || val != "" {
			t.Errorf("ResolveForSubprocess(%q) = (%q, %v, %v), want ErrModelKeyForbidden", ref, val, ok, err)
		}
	}

	// Put with a composite value containing the model key MUST be blocked.
	hComp := vault.Put("CUSTOM_HDR", "Authorization: Bearer "+modelKey)
	if vault.HasHandle(hComp.ID) {
		t.Fatalf("composite model key handle should not be active")
	}
	if val, ok, err := vault.ResolveForSubprocess(hComp.ID); !errors.Is(err, ErrModelKeyForbidden) || ok || val != "" {
		t.Fatalf("ResolveForSubprocess(composite Put) = (%q, %v, %v), want ErrModelKeyForbidden", val, ok, err)
	}

	// Put using a previously observed model-key alias label is also blocked (defense-in-depth).
	hAliasedLabel := vault.Put("AUTH_HEADER", "unrelated-dev-value-9999")
	if vault.HasHandle(hAliasedLabel.ID) {
		t.Fatalf("modelKeyNames-aliased label handle should not be active")
	}
	if val, ok, err := vault.ResolveForSubprocess(hAliasedLabel.ID); !errors.Is(err, ErrModelKeyForbidden) || ok || val != "" {
		t.Fatalf("ResolveForSubprocess(aliased label Put) = (%q, %v, %v), want ErrModelKeyForbidden", val, ok, err)
	}
}

func TestVaultCloseZeroesMemoryAndDropsRefs(t *testing.T) {
	vault := NewVault(nil)
	h := vault.Put("DEPLOY_SECRET", "super-secret-buffer-value-99")
	if !vault.HasHandle(h.ID) || vault.Len() != 1 {
		t.Fatalf("expected 1 active handle before Close")
	}

	// Grab a direct slice reference to verify Close() zeroes the backing array in-place.
	vault.mu.RLock()
	backing := vault.entries[h.ID].value
	vault.mu.RUnlock()

	vault.Close()
	vault.Close() // idempotent

	for i, b := range backing {
		if b != 0 {
			t.Fatalf("backing byte %d was not zeroed on Close(): got %d", i, b)
		}
	}
	if vault.HasHandle(h.ID) || vault.Len() != 0 {
		t.Fatalf("handles still present after Close()")
	}
	if val, ok, err := vault.ResolveForSubprocess(h.ID); err != nil || ok || val != "" {
		t.Fatalf("ResolveForSubprocess after Close() = (%q, %v, %v), want empty/false/nil", val, ok, err)
	}
	// Reserved model keys remain forbidden even after Close().
	if _, _, err := vault.ResolveForSubprocess("OPENAI_API_KEY"); !errors.Is(err, ErrModelKeyForbidden) {
		t.Fatalf("model key after Close() got err=%v, want ErrModelKeyForbidden", err)
	}
	// Put after Close returns zero handle and stores nothing.
	if h2 := vault.Put("AFTER_CLOSE", "after-close-secret-1234"); !h2.IsZero() || vault.Len() != 0 {
		t.Fatalf("Put after Close() unexpectedly stored %#v", h2)
	}
	// SeedFromEnv after Close still strips secrets from cleanEnv (fail-closed).
	clean, hidden := vault.SeedFromEnv([]string{"PATH=/bin", "GITHUB_TOKEN=ghp_closed12345678", "OPENAI_API_KEY=sk-closed12345678"}, nil)
	if !slices.Equal(clean, []string{"PATH=/bin"}) || len(hidden) != 0 {
		t.Fatalf("SeedFromEnv after Close(): clean=%v hidden=%v", clean, hidden)
	}
}

func TestVaultWindowIsolationAndConcurrency(t *testing.T) {
	v1 := NewVault(nil)
	v2 := NewVault(nil)
	defer v1.Close()
	defer v2.Close()

	h1 := v1.Put("TOKEN", "window1-secret-aaaa1111")
	h2 := v2.Put("TOKEN", "window2-secret-bbbb2222")

	// Separate vaults must allocate distinct high-entropy IDs and never resolve another window's handle (ceae71735a36).
	if h1.ID == h2.ID {
		t.Fatalf("separate vaults produced colliding handle ID: %q", h1.ID)
	}
	if val, ok, err := v2.ResolveForSubprocess(h1.ID); err != nil || ok || val != "" {
		t.Fatalf("v2 resolved v1 handle %q: (%q, %v, %v), want empty/false/nil", h1.ID, val, ok, err)
	}
	if v2.HasHandle(h1.ID) {
		t.Fatalf("v2.HasHandle(%q) = true, want false for foreign vault handle", h1.ID)
	}

	val1, ok1, err1 := v1.ResolveForSubprocess(h1.ID)
	val2, ok2, err2 := v2.ResolveForSubprocess(h2.ID)
	if err1 != nil || !ok1 || val1 != "window1-secret-aaaa1111" ||
		err2 != nil || !ok2 || val2 != "window2-secret-bbbb2222" {
		t.Fatalf("window isolation broken: v1=(%q,%v,%v) v2=(%q,%v,%v)", val1, ok1, err1, val2, ok2, err2)
	}
	if v1.Scrubber().MatchesValue("window2-secret-bbbb2222") {
		t.Fatalf("v2 secret leaked into v1 scrubber")
	}

	// Concurrent Put / Resolve / HasHandle / Close stress test.
	v3 := NewVault(nil)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 50 {
				h := v3.Put(fmt.Sprintf("TOK_%d_%d", id, i), fmt.Sprintf("synthetic-secret-%d-%d", id, i))
				_ = v3.HasHandle(h.ID)
				_, _, _ = v3.ResolveForSubprocess(h.ID)
				_, _, _ = v3.ResolveForSubprocess("OPENAI_API_KEY")
			}
		}(g)
	}
	wg.Wait()
	v3.Close()
}

func TestVaultSeedDuplicateEnvOverwritesAndZeroesPrevious(t *testing.T) {
	scrubber := NewSecretScrubber()
	vault := NewVault(scrubber)
	defer vault.Close()

	_, hidden := vault.SeedFromEnv([]string{
		"GITHUB_TOKEN=ghp_oldtokenvalue12345",
	}, nil)
	if !slices.Equal(hidden, []string{"GITHUB_TOKEN"}) {
		t.Fatalf("unexpected hidden: %v", hidden)
	}
	vault.mu.RLock()
	id := vault.byEnvName["GITHUB_TOKEN"]
	oldBuf := vault.entries[id].value
	vault.mu.RUnlock()

	_, _ = vault.SeedFromEnv([]string{
		"GITHUB_TOKEN=ghp_newtokenvalue67890",
	}, nil)
	for i, b := range oldBuf {
		if b != 0 {
			t.Fatalf("old buffer byte %d not zeroed on overwrite: %d", i, b)
		}
	}
	val, ok, err := vault.ResolveForSubprocess("GITHUB_TOKEN")
	if err != nil || !ok || val != "ghp_newtokenvalue67890" {
		t.Fatalf("overwritten secret = (%q, %v, %v)", val, ok, err)
	}
	// Both old and new values remain registered in scrubber for redaction.
	if !scrubber.MatchesValue("ghp_oldtokenvalue12345") || !scrubber.MatchesValue("ghp_newtokenvalue67890") {
		t.Fatalf("scrubber should retain both old and new secret values")
	}
}

func TestVaultRefusesShortDevSecretInjection(t *testing.T) {
	scrubber := NewSecretScrubber()
	vault := NewVault(scrubber)
	defer vault.Close()

	clean, hidden := vault.SeedFromEnv([]string{
		"TEST_PIN=123456",
		"SAFE_VAR=hello",
	}, []string{"TEST_PIN"})
	if !slices.Equal(clean, []string{"SAFE_VAR=hello"}) {
		t.Fatalf("clean env leaked short dev secret: %v", clean)
	}
	if !slices.Equal(hidden, []string{"TEST_PIN"}) {
		t.Fatalf("hidden = %v, want [TEST_PIN]", hidden)
	}
	if val, ok, err := vault.ResolveForSubprocess("TEST_PIN"); !errors.Is(err, ErrSecretTooShort) || ok || val != "" {
		t.Fatalf("ResolveForSubprocess(short seeded TEST_PIN) = (%q, %v, %v), want ErrSecretTooShort", val, ok, err)
	}

	hShort := vault.Put("PIN_HANDLE", "654321")
	if vault.HasHandle(hShort.ID) {
		t.Fatalf("HasHandle returned true for short unredactable secret")
	}
	if val, ok, err := vault.ResolveForSubprocess(hShort.ID); !errors.Is(err, ErrSecretTooShort) || ok || val != "" {
		t.Fatalf("ResolveForSubprocess(short Put handle) = (%q, %v, %v), want ErrSecretTooShort", val, ok, err)
	}
}

func TestCleanSubprocessEnvAndMultilineAndStreamCommit(t *testing.T) {
	sc := NewSecretScrubber("config-model-secret-9999")
	env := []string{
		"PATH=/usr/bin",
		"DORO_NESTED=1",
		"OPENAI_API_KEY=sk-model-live-12345678",
		"MODEL_ALIAS=sk-model-live-12345678",
		"GITHUB_TOKEN=ghp_devsecret12345678",
		"DEPLOY_CRED=custom-deploy-cred-1234",
		"SHORT_CRED=123456",
		"CONFIG_ALIAS=config-model-secret-9999",
		"PLAIN_FLAG=enabled",
	}
	cleaned := CleanSubprocessEnv(env, sc, []string{"DEPLOY_CRED", "SHORT_CRED"})
	want := []string{"PATH=/usr/bin", "DORO_NESTED=1", "PLAIN_FLAG=enabled"}
	if !slices.Equal(cleaned, want) {
		t.Fatalf("CleanSubprocessEnv = %v, want %v", cleaned, want)
	}

	// Multiline redaction preserving exact line count (LF and CRLF secrets).
	msc := NewSecretScrubber()
	msc.AddValue("BEGIN-SECRET-L1\r\nMIDDLE-SECRET-L2\r\nEND-SECRET-L3")
	doc := "ok\npre BEGIN-SECRET-L1\nMIDDLE-SECRET-L2\nEND-SECRET-L3 post\ndone"
	redacted := msc.RedactLinesPreservingNewlines(doc)
	wantDoc := "ok\npre ***\n***\n*** post\ndone"
	if redacted != wantDoc {
		t.Fatalf("RedactLinesPreservingNewlines = %q, want %q", redacted, wantDoc)
	}

	// SafeStreamCommitLen: unrelated ready line commits immediately; partial secret & '*' cascade hold tail; UTF-8 safe.
	ssc := NewSecretScrubber("my-secret-line1\nline2", "***aaaaa")
	readyLine := []byte("READY on port 8080\n")
	if n := ssc.SafeStreamCommitLen(readyLine); n != len(readyLine) {
		t.Fatalf("SafeStreamCommitLen(readyLine) = %d, want %d", n, len(readyLine))
	}
	partial := []byte("log: my-secret")
	if n := ssc.SafeStreamCommitLen(partial); n != len("log: ") {
		t.Fatalf("SafeStreamCommitLen(partial) = %d, want %d", n, len("log: "))
	}
	cascadeTail := []byte("log: ***aaa")
	if n := ssc.SafeStreamCommitLen(cascadeTail); n != len("log: ") {
		t.Fatalf("SafeStreamCommitLen(cascadeTail) = %d, want %d", n, len("log: "))
	}
	incompleteUTF8 := []byte{'o', 'k', 0xe4, 0xb8} // incomplete 3-byte rune
	if n := ssc.SafeStreamCommitLen(incompleteUTF8); n != 2 {
		t.Fatalf("SafeStreamCommitLen(incompleteUTF8) = %d, want 2", n)
	}
}
