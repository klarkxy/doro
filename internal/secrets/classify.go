package secrets

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"
)

// SecretClass distinguishes doro's own model provider credentials (strictly
// forbidden from entering any child process) from developer/workspace secrets
// (hidden from JS enumeration/reads and optionally passed explicitly to an
// authorized subprocess via a per-window Vault).
type SecretClass uint8

const (
	// ClassNone denotes an ordinary non-secret environment variable.
	ClassNone SecretClass = iota

	// ClassModelKey denotes one of doro's reserved model provider API key
	// environment variables. Model keys are NEVER stored in a Vault or passed
	// to any child process.
	ClassModelKey

	// ClassDevSecret denotes a developer or workspace credential (by env var
	// name pattern, explicit extra configuration, or secret value pattern).
	ClassDevSecret
)

// String returns a human-readable identifier for c.
func (c SecretClass) String() string {
	switch c {
	case ClassModelKey:
		return "model_key"
	case ClassDevSecret:
		return "dev_secret"
	default:
		return "none"
	}
}

var devSecretExactNames = map[string]struct{}{
	"DATABASE_URL":          {},
	"DATABASE_URI":          {},
	"REDIS_URL":             {},
	"REDIS_URI":             {},
	"POSTGRES_URL":          {},
	"POSTGRESQL_URL":        {},
	"MONGODB_URI":           {},
	"MONGO_URI":             {},
	"AMQP_URL":              {},
	"RABBITMQ_URL":          {},
	"DSN":                   {},
	"GH_TOKEN":              {},
	"GITHUB_TOKEN":          {},
	"NPM_TOKEN":             {},
	"AWS_SECRET_ACCESS_KEY": {},
	"AWS_SESSION_TOKEN":     {},
	"PGPASSWORD":            {},
	"MYSQL_PWD":             {},
	"API_KEY":               {},
	"APIKEY":                {},
	"TOKEN":                 {},
	"SECRET":                {},
	"PASSWORD":              {},
	"PASSWD":                {},
	"PRIVATE_KEY":           {},
	"CONNECTION_STRING":     {},
}

var devSecretSuffixes = []string{
	"_API_KEY",
	"_APIKEY",
	"_TOKEN",
	"_SECRET",
	"_SECRET_KEY",
	"_SECRET_ACCESS_KEY",
	"_PASSWORD",
	"_PASSWD",
	"_PRIVATE_KEY",
	"_DSN",
	"_CONNECTION_STRING",
}

// ClassifyEnvVar classifies an environment variable by its name, its value,
// and any caller-supplied extra secret variable names.
//
// Reserved doro model API keys (DefaultSecretEnvVars) always classify as
// ClassModelKey, even if also listed in extraNames. Protected internal
// recursion guards (DORO_NESTED, DORO_NESTING_DEPTH) always classify as
// ClassNone.
func ClassifyEnvVar(key, val string, extraNames []string) SecretClass {
	k := strings.TrimSpace(key)
	if IsSecretEnvVar(k) {
		return ClassModelKey
	}
	if IsProtectedInternalEnvVar(k) {
		return ClassNone
	}
	for _, extra := range extraNames {
		if e := strings.TrimSpace(extra); e != "" && strings.EqualFold(k, e) {
			return ClassDevSecret
		}
	}
	if DetectSecretEnvName(k) {
		return ClassDevSecret
	}
	if DetectSecretValue(val) {
		return ClassDevSecret
	}
	return ClassNone
}

// DetectSecretEnvName reports whether key matches a common developer secret
// environment variable name or suffix pattern (case-insensitive).
// Callers that must distinguish doro's reserved model keys from developer
// secrets should use ClassifyEnvVar.
func DetectSecretEnvName(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	if _, ok := devSecretExactNames[upper]; ok {
		return true
	}
	for _, suffix := range devSecretSuffixes {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}

// DetectSecretValue reports whether val resembles a credential literal:
// a connection string with embedded user:pass@ credentials, a PEM private key
// block, or a recognized provider token prefix (sk-*, ghp_/gho_/ghs_/github_pat_*,
// AKIA*/ASIA*, AIza*, xox*-*).
func DetectSecretValue(val string) bool {
	v := strings.TrimSpace(val)
	if len(v) < MinRedactSecretLen {
		return false
	}
	if hasPEMPrivateKey(v) {
		return true
	}
	if extractCredentialFromURL(v) != "" {
		return true
	}
	if hasDSNPassword(v) {
		return true
	}
	// Strip optional HTTP Authorization scheme prefix ("Bearer <token>") when
	// inspecting single-token values.
	cand := v
	if len(cand) > 7 && strings.EqualFold(cand[:7], "Bearer ") {
		rest := strings.TrimSpace(cand[7:])
		if len(rest) >= MinRedactSecretLen && !strings.ContainsAny(rest, " \t\r\n") {
			return true
		}
		cand = rest
	}
	return hasKnownTokenPrefix(cand)
}

func hasPEMPrivateKey(v string) bool {
	beginIdx := strings.Index(v, "-----BEGIN ")
	if beginIdx < 0 {
		return false
	}
	rest := v[beginIdx+len("-----BEGIN "):]
	privIdx := strings.Index(rest, "PRIVATE KEY")
	if privIdx < 0 {
		return false
	}
	return strings.Contains(rest[privIdx+len("PRIVATE KEY"):], "-----")
}

func hasKnownTokenPrefix(v string) bool {
	if strings.ContainsAny(v, " \t\r\n") {
		return false
	}
	switch {
	case strings.HasPrefix(v, "sk-"):
		return isTokenBody(v[len("sk-"):], 7)
	case strings.HasPrefix(v, "sk_live_"):
		return isTokenBody(v[len("sk_live_"):], 6)
	case strings.HasPrefix(v, "sk_test_"):
		return isTokenBody(v[len("sk_test_"):], 6)
	case strings.HasPrefix(v, "github_pat_"):
		return isTokenBody(v[len("github_pat_"):], 6)
	case strings.HasPrefix(v, "ghp_"),
		strings.HasPrefix(v, "gho_"),
		strings.HasPrefix(v, "ghs_"),
		strings.HasPrefix(v, "ghu_"),
		strings.HasPrefix(v, "ghr_"):
		return isTokenBody(v[4:], 6)
	case strings.HasPrefix(v, "AKIA"), strings.HasPrefix(v, "ASIA"):
		return isTokenBody(v[4:], 8)
	case strings.HasPrefix(v, "AIza"):
		return isTokenBody(v[4:], 8)
	case len(v) >= 11 && strings.HasPrefix(v, "xox") && v[3] >= 'a' && v[3] <= 'z' && v[4] == '-':
		return isTokenBody(v[5:], 6)
	default:
		return false
	}
}

func isTokenBody(body string, minLen int) bool {
	if len(body) < minLen {
		return false
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// extractCredentialFromURL returns the non-empty password component of a
// scheme://user:pass@host (or scheme://:pass@host) URL, or "" if none exists.
func extractCredentialFromURL(v string) string {
	schemeEnd := strings.Index(v, "://")
	if schemeEnd <= 0 {
		return ""
	}
	scheme := v[:schemeEnd]
	if !isValidURLScheme(scheme) {
		return ""
	}
	// First try standard net/url parsing.
	if u, err := url.Parse(v); err == nil && u.User != nil {
		if pass, ok := u.User.Password(); ok && pass != "" {
			return pass
		}
	}
	// Fallback for URLs whose password contains unescaped special characters
	// (e.g. an unescaped '@' or '#' inside the authority before the first '/').
	rest := v[schemeEnd+3:]
	authEnd := strings.IndexAny(rest, "/?#")
	authority := rest
	if authEnd >= 0 {
		authority = rest[:authEnd]
	}
	at := strings.LastIndexByte(authority, '@')
	if at <= 0 {
		return ""
	}
	userinfo := authority[:at]
	colon := strings.IndexByte(userinfo, ':')
	if colon < 0 {
		return ""
	}
	pass := userinfo[colon+1:]
	if pass == "" {
		return ""
	}
	return pass
}

func isValidURLScheme(scheme string) bool {
	if len(scheme) == 0 {
		return false
	}
	for i := 0; i < len(scheme); i++ {
		c := scheme[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
				return false
			}
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '+' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// hasDSNPassword catches common non-URL DSN formats carrying inline passwords:
//   - Go MySQL DSN: user:pass@tcp(host:3306)/db or user:pass@unix(/sock)/db
//   - PostgreSQL libpq keyword DSN: host=... user=... password=...
func hasDSNPassword(v string) bool {
	return extractDSNPassword(v) != ""
}

// extractDSNPassword extracts an inline password from Go MySQL or libpq/ODBC
// key=value DSN strings, or returns "" when none is present.
func extractDSNPassword(v string) string {
	// Go MySQL driver DSN: user:pass@tcp(...) / user:pass@unix(...)
	for _, proto := range []string{"@tcp(", "@unix("} {
		if idx := strings.Index(v, proto); idx > 0 {
			userinfo := v[:idx]
			if !strings.ContainsAny(userinfo, " \t\r\n") {
				if colon := strings.IndexByte(userinfo, ':'); colon >= 0 && colon+1 < len(userinfo) {
					return userinfo[colon+1:]
				}
			}
		}
	}
	// libpq / ODBC key=value DSN containing both a connection anchor and password=...
	lower := strings.ToLower(v)
	if (strings.Contains(lower, "password=") || strings.Contains(lower, "pwd=")) &&
		(strings.Contains(lower, "host=") || strings.Contains(lower, "server=") ||
			strings.Contains(lower, "dbname=") || strings.Contains(lower, "database=") ||
			strings.Contains(lower, "user=")) {
		for _, field := range strings.FieldsFunc(v, func(r rune) bool {
			return r == ' ' || r == '\t' || r == ';'
		}) {
			k, val, ok := strings.Cut(field, "=")
			if !ok {
				continue
			}
			kl := strings.ToLower(strings.TrimSpace(k))
			vl := strings.Trim(strings.TrimSpace(val), `"'`)
			if (kl == "password" || kl == "pwd") && vl != "" {
				return vl
			}
		}
	}
	return ""
}

// escapedVariants returns the raw trimmed secret value along with its JSON-
// escaped (both standard Go HTML-escaped and JS JSON.stringify non-HTML-escaped)
// and URL-escaped (QueryEscape, PathEscape, ECMA-262 encodeURIComponent) forms,
// plus any embedded password (>= MinRedactSecretLen) extracted from a
// credential-bearing URL. Values shorter than MinRedactSecretLen are omitted.
func escapedVariants(raw string) []string {
	v := strings.TrimSpace(raw)
	if len(v) < MinRedactSecretLen {
		return nil
	}
	seen := make(map[string]struct{}, 8)
	out := make([]string, 0, 8)
	add := func(s string) {
		s = strings.TrimSpace(s)
		if len(s) < MinRedactSecretLen {
			return
		}
		if _, exists := seen[s]; exists {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}

	addWithEscapes := func(lit string) {
		add(lit)
		// Go json.Marshal encoding (escapes <, >, &, ", \, control chars).
		if jb, err := json.Marshal(lit); err == nil && len(jb) >= 2 {
			add(string(jb[1 : len(jb)-1]))
		}
		// JS JSON.stringify encoding (SetEscapeHTML(false)).
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(lit); err == nil {
			s := strings.TrimSuffix(buf.String(), "\n")
			if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
				add(s[1 : len(s)-1])
			}
		}
		// URL query, path, and JS encodeURIComponent forms.
		qe := url.QueryEscape(lit)
		add(qe)
		if strings.ContainsRune(qe, '+') {
			add(strings.ReplaceAll(qe, "+", "%20"))
		}
		add(url.PathEscape(lit))
		add(encodeURIComponent(lit))
	}

	addWithEscapes(v)
	// For multiline secrets, register both LF-normalized and CRLF-normalized
	// forms so CRLF<->LF normalization (e.g. unified diffs, Windows pipes)
	// never breaks literal matching.
	if strings.ContainsAny(v, "\r\n") {
		lf := strings.ReplaceAll(strings.ReplaceAll(v, "\r\n", "\n"), "\r", "\n")
		if lf != v {
			addWithEscapes(lf)
		}
		crlf := strings.ReplaceAll(lf, "\n", "\r\n")
		if crlf != v && crlf != lf {
			addWithEscapes(crlf)
		}
	}

	// If v is a credential-bearing URL (e.g. DATABASE_URL) or a MySQL/libpq DSN,
	// also register its embedded password (both raw and URL-decoded) when
	// >= MinRedactSecretLen so driver errors printing only the password are redacted.
	if pass := extractCredentialFromURL(v); pass != "" {
		addWithEscapes(pass)
		if decoded, err := url.QueryUnescape(pass); err == nil && decoded != pass {
			addWithEscapes(decoded)
		}
	}
	if dsnPass := extractDSNPassword(v); dsnPass != "" {
		addWithEscapes(dsnPass)
		if decoded, err := url.QueryUnescape(dsnPass); err == nil && decoded != dsnPass {
			addWithEscapes(decoded)
		}
	}
	return out
}

// encodeURIComponent matches ECMA-262 encodeURIComponent escaping semantics so
// JS URL-encoded secrets are reliably redacted.
func encodeURIComponent(s string) string {
	const hex = "0123456789ABCDEF"
	var sb strings.Builder
	sb.Grow(len(s))
	changed := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '!' || c == '~' || c == '*' ||
			c == '\'' || c == '(' || c == ')' {
			if changed {
				sb.WriteByte(c)
			}
			continue
		}
		if !changed {
			sb.WriteString(s[:i])
			changed = true
		}
		sb.WriteByte('%')
		sb.WriteByte(hex[c>>4])
		sb.WriteByte(hex[c&0x0F])
	}
	if !changed {
		return s
	}
	return sb.String()
}
