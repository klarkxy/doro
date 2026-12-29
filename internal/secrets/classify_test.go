package secrets

import "testing"

func TestClassifyEnvVarModelKeys(t *testing.T) {
	modelVars := []string{
		"DORO_API_KEY",
		"doro_api_key",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"  openai_api_key  ",
	}
	for _, key := range modelVars {
		// Even if listed in extraNames or holding a short placeholder value,
		// reserved model keys MUST remain ClassModelKey (never downgraded).
		if got := ClassifyEnvVar(key, "short", []string{key, "OPENAI_API_KEY"}); got != ClassModelKey {
			t.Errorf("ClassifyEnvVar(%q) = %s, want %s", key, got, ClassModelKey)
		}
	}
}

func TestClassifyEnvVarDevSecretNames(t *testing.T) {
	devNames := []string{
		"STRIPE_API_KEY",
		"SENDGRID_APIKEY",
		"CUSTOM_TOKEN",
		"GH_TOKEN",
		"GITHUB_TOKEN",
		"NPM_TOKEN",
		"APP_SECRET",
		"STRIPE_SECRET_KEY",
		"AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN",
		"DB_PASSWORD",
		"FTP_PASSWD",
		"PGPASSWORD",
		"MYSQL_PWD",
		"SIGNING_PRIVATE_KEY",
		"DATABASE_URL",
		"REDIS_URL",
		"DSN",
		"SENTRY_DSN",
		"AZURE_CONNECTION_STRING",
		"database_url",
		"github_token",
	}
	for _, key := range devNames {
		if !DetectSecretEnvName(key) {
			t.Errorf("DetectSecretEnvName(%q) = false, want true", key)
		}
		if got := ClassifyEnvVar(key, "ordinary-placeholder", nil); got != ClassDevSecret {
			t.Errorf("ClassifyEnvVar(%q) = %s, want %s", key, got, ClassDevSecret)
		}
	}
}

func TestClassifyEnvVarExtraNames(t *testing.T) {
	extra := []string{"CORP_DEPLOY_KEY", "  internal_signing_blob "}
	if got := ClassifyEnvVar("CORP_DEPLOY_KEY", "plain-val", extra); got != ClassDevSecret {
		t.Fatalf("extra name exact match: got %s, want %s", got, ClassDevSecret)
	}
	if got := ClassifyEnvVar("INTERNAL_SIGNING_BLOB", "plain-val", extra); got != ClassDevSecret {
		t.Fatalf("extra name case-insensitive match: got %s, want %s", got, ClassDevSecret)
	}
	// Recursion guards stay ClassNone even if passed in extraNames.
	for _, guard := range []string{"DORO_NESTED", "DORO_NESTING_DEPTH"} {
		if got := ClassifyEnvVar(guard, "1", []string{guard}); got != ClassNone {
			t.Errorf("protected guard %q classified as %s, want %s", guard, got, ClassNone)
		}
	}
}

func TestClassifyEnvVarValuePatterns(t *testing.T) {
	secretValues := []struct {
		name string
		val  string
	}{
		{"postgres_dsn", "postgres://appuser:SynthPass99@db.internal:5432/app"},
		{"redis_pass_only_dsn", "redis://:SynthRedisPass99@127.0.0.1:6379/0"},
		{"https_proxy_creds", "https://alice:SynthProxyPass@proxy.corp:8080"},
		{"unescaped_at_in_url_pass", "mongodb+srv://user:p@ssword99@cluster.internal/db"},
		{"mysql_tcp_dsn", "app:SynthMysql99@tcp(127.0.0.1:3306)/dbname"},
		{"libpq_kv_dsn", "host=db.internal port=5432 user=app password=SynthLibpq99 dbname=app"},
		{"pem_rsa", "-----BEGIN RSA PRIVATE KEY-----\nMIIEFAKEKEYDATA\n-----END RSA PRIVATE KEY-----"},
		{"pem_pkcs8", "-----BEGIN PRIVATE KEY-----\\nMIIEFAKE\\n-----END PRIVATE KEY-----"},
		{"pem_openssh", "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjE=\n-----END OPENSSH PRIVATE KEY-----"},
		{"sk_prefix", "sk-synth-1234567890abcdef"},
		{"sk_live_prefix", "sk_live_synth1234567890"},
		{"ghp_prefix", "ghp_syntheticToken1234567890"},
		{"gho_prefix", "gho_syntheticToken1234567890"},
		{"ghs_prefix", "ghs_syntheticToken1234567890"},
		{"github_pat_prefix", "github_pat_synthetic1234567890"},
		{"aws_akia", "AKIAIOSFODNN7SYNTH99"},
		{"aws_asia", "ASIAIOSFODNN7SYNTH99"},
		{"google_aiza", "AIzaSySyntheticKey1234567890"},
		{"slack_xoxb", "xoxb-1234567890-synthetic"},
		{"slack_xoxp", "xoxp-1234567890-synthetic"},
		{"bearer_header", "Bearer syntheticOpaqueToken9988"},
	}

	for _, tc := range secretValues {
		t.Run(tc.name, func(t *testing.T) {
			if !DetectSecretValue(tc.val) {
				t.Errorf("DetectSecretValue(%q) = false, want true", tc.val)
			}
			if got := ClassifyEnvVar("MY_CONFIG_VAR", tc.val, nil); got != ClassDevSecret {
				t.Errorf("ClassifyEnvVar(MY_CONFIG_VAR, %q) = %s, want %s", tc.val, got, ClassDevSecret)
			}
		})
	}
}

func TestClassifyEnvVarNonSecretsNoFalsePositives(t *testing.T) {
	nonSecrets := []struct {
		key string
		val string
	}{
		{"PATH", "/usr/local/bin:/usr/bin"},
		{"HOME", "/home/alice"},
		{"PWD", "/workspace/project"},
		{"OLDPWD", "/workspace"},
		{"NODE_ENV", "development"},
		{"CI", "true"},
		{"DORO_NESTED", "1"},
		{"DORO_NESTING_DEPTH", "2"},
		{"TOKEN_LIMIT", "8192"},
		{"MAX_TOKENS", "4096"},
		{"PASSWORD_MIN_LENGTH", "12"},
		{"API_KEY_HEADER", "X-Api-Key"},
		{"SSH_PUBLIC_KEY", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakePublicKey"},
		{"PUBLIC_PEM", "-----BEGIN PUBLIC KEY-----\nMFkwEwYHKoZIzj0CAQY=\n-----END PUBLIC KEY-----"},
		{"TLS_CERT", "-----BEGIN CERTIFICATE-----\nMIIDFakeCert\n-----END CERTIFICATE-----"},
		{"DATABASE_HOST", "db.internal"},
		{"DATABASE_PORT", "5432"},
		{"HTTP_PROXY", "http://proxy.internal:8080"},
		{"REPO_URL", "https://example.com/users/alice@example.com/repo"},
		{"SSH_CLONE", "ssh://git@github.com/klarkxy/doro.git"},
		{"PG_NO_PASS", "postgres://alice@db.internal:5432/app"},
		{"PG_EMPTY_PASS", "postgres://alice:@db.internal:5432/app"},
		{"LOCALE_CODE", "sk-SK"},
		{"SHORT_SK", "sk-123"},
		{"SHORT_XOX", "xox-hi"},
		{"SENTENCE", "sk-this has spaces in it"},
		{"GOOGLE_APPLICATION_CREDENTIALS", "/etc/doro/adc.json"},
		{"LIBPQ_NO_PASS", "host=db.internal port=5432 user=app dbname=app"},
	}

	for _, tc := range nonSecrets {
		if got := ClassifyEnvVar(tc.key, tc.val, nil); got != ClassNone {
			t.Errorf("ClassifyEnvVar(%q, %q) = %s, want %s", tc.key, tc.val, got, ClassNone)
		}
	}
}

func TestSecretClassString(t *testing.T) {
	if ClassNone.String() != "none" || ClassModelKey.String() != "model_key" || ClassDevSecret.String() != "dev_secret" {
		t.Fatalf("unexpected SecretClass strings: %q %q %q", ClassNone, ClassModelKey, ClassDevSecret)
	}
}
