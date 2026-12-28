package config

import (
	"errors"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestParseBoolConfiguration(t *testing.T) {
	tests := []struct {
		name     string
		value    *string
		fallback bool
		want     bool
		wantErr  bool
	}{
		{name: "unset uses false fallback", fallback: false, want: false},
		{name: "unset uses true fallback", fallback: true, want: true},
		{name: "empty uses fallback", value: stringPointer("  "), fallback: true, want: true},
		{name: "one", value: stringPointer("1"), want: true},
		{name: "lowercase t", value: stringPointer("t"), want: true},
		{name: "uppercase T", value: stringPointer("T"), want: true},
		{name: "uppercase true", value: stringPointer("TRUE"), want: true},
		{name: "lowercase true", value: stringPointer("true"), want: true},
		{name: "title true", value: stringPointer("True"), want: true},
		{name: "zero", value: stringPointer("0"), want: false},
		{name: "lowercase f", value: stringPointer("f"), want: false},
		{name: "uppercase F", value: stringPointer("F"), want: false},
		{name: "uppercase false", value: stringPointer("FALSE"), want: false},
		{name: "lowercase false", value: stringPointer("false"), want: false},
		{name: "title false", value: stringPointer("False"), want: false},
		{name: "invalid", value: stringPointer("treu"), wantErr: true},
	}

	const key = "SECOND_CONTEXT_TEST_BOOL"
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setOptionalEnv(t, key, test.value)
			got, err := parseBool(key, test.fallback)
			if (err != nil) != test.wantErr {
				t.Fatalf("parseBool() error = %v, wantErr %v", err, test.wantErr)
			}
			if err == nil && got != test.want {
				t.Fatalf("parseBool() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestLoadRejectsInvalidBooleanConfiguration(t *testing.T) {
	for _, key := range []string{"AUTH_ENABLED", "HTTP_METRICS_ENABLED", "POSTGRES_ENABLED"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("AUTH_ENABLED", "false")
			t.Setenv("HTTP_METRICS_ENABLED", "true")
			t.Setenv("POSTGRES_ENABLED", "false")
			t.Setenv(key, "not-a-boolean")

			_, err := Load()
			if err == nil {
				t.Fatalf("Load() accepted invalid %s", key)
			}
			if !strings.Contains(err.Error(), key) {
				t.Fatalf("Load() error %q does not identify %s", err, key)
			}
		})
	}
}

func TestParseAuthTokensConfiguration(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		want      []AuthTokenConfig
		wantError bool
	}{
		{name: "unset", value: "", want: nil},
		{name: "blank", value: "   ", want: nil},
		{name: "bare token", value: "secret-token", wantError: true},
		{name: "blank subject", value: "=secret-token", wantError: true},
		{name: "blank token", value: "tenant-a=", wantError: true},
		{name: "empty entry", value: "tenant-a=token-a,", wantError: true},
		{name: "duplicate normalized subject", value: "tenant-a=token-a, tenant-a =token-b", wantError: true},
		{name: "duplicate normalized token", value: "tenant-a=token-a,tenant-b= token-a ", wantError: true},
		{
			name:  "valid multi-user",
			value: "tenant-a=token-a, tenant-b=token=b",
			want: []AuthTokenConfig{
				{Subject: "tenant-a", Token: "token-a"},
				{Subject: "tenant-b", Token: "token=b"},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseAuthTokens(test.value)
			if (err != nil) != test.wantError {
				t.Fatalf("parseAuthTokens() error = %v, wantError %v", err, test.wantError)
			}
			if err != nil {
				if strings.Contains(err.Error(), "secret-token") ||
					strings.Contains(err.Error(), "token-a") ||
					strings.Contains(err.Error(), "token-b") {
					t.Fatalf("configuration error disclosed a token value: %v", err)
				}
				return
			}
			if len(got) != len(test.want) {
				t.Fatalf("parseAuthTokens() = %#v, want %#v", got, test.want)
			}
			for index := range got {
				if got[index] != test.want[index] {
					t.Fatalf("parseAuthTokens()[%d] = %#v, want %#v", index, got[index], test.want[index])
				}
			}
		})
	}
}

func TestParseTrustedProxyCIDRsConfiguration(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		want      []netip.Prefix
		wantError bool
	}{
		{name: "unset trusts no proxies", value: "", want: nil},
		{name: "blank trusts no proxies", value: "  ", want: nil},
		{
			name:  "IPv4 and IPv6",
			value: "10.20.0.9/16, 2001:db8:abcd::1/48",
			want: []netip.Prefix{
				netip.MustParsePrefix("10.20.0.0/16"),
				netip.MustParsePrefix("2001:db8:abcd::/48"),
			},
		},
		{
			name:  "IPv4-mapped IPv6 normalizes to IPv4",
			value: "::ffff:192.0.2.8/120",
			want:  []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		},
		{name: "address without prefix", value: "192.0.2.1", wantError: true},
		{name: "empty entry", value: "192.0.2.0/24,", wantError: true},
		{name: "invalid prefix", value: "not-a-network", wantError: true},
		{name: "overbroad mapped prefix", value: "::ffff:0:0/80", wantError: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseTrustedProxyCIDRs(test.value)
			if (err != nil) != test.wantError {
				t.Fatalf("parseTrustedProxyCIDRs() error = %v, wantError %v", err, test.wantError)
			}
			if err != nil {
				return
			}
			if len(got) != len(test.want) {
				t.Fatalf("parseTrustedProxyCIDRs() = %#v, want %#v", got, test.want)
			}
			for index := range got {
				if got[index] != test.want[index] {
					t.Fatalf("parseTrustedProxyCIDRs()[%d] = %v, want %v", index, got[index], test.want[index])
				}
			}
		})
	}
}

func TestLoadRejectsInvalidTrustedProxyCIDRs(t *testing.T) {
	t.Setenv("HTTP_TRUSTED_PROXY_CIDRS", "192.0.2.1")

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "HTTP_TRUSTED_PROXY_CIDRS") {
		t.Fatalf("Load() error = %v, want trusted proxy configuration error", err)
	}
}

func TestLoadRequiresAuthOutsideDevelopment(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("AUTH_ENABLED", "false")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AUTH_ENABLED") {
		t.Fatalf("expected production without auth to fail, got %v", err)
	}

	t.Setenv("AUTH_ENABLED", "true")
	t.Setenv("AUTH_BEARER_TOKENS", "user-a=secret-token-a")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected production with auth enabled to succeed, got %v", err)
	}
	if !cfg.App.DisableDebugEndpoints {
		t.Fatalf("expected production to disable debug endpoints")
	}

	t.Setenv("DEBUG_ENDPOINTS_ENABLED", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DEBUG_ENDPOINTS_ENABLED") {
		t.Fatalf("expected production with DEBUG_ENDPOINTS_ENABLED=true to fail, got %v", err)
	}
}

func TestPostgresConnectionStringEscapesSpecialCharacters(t *testing.T) {
	cfg := PostgresConfig{
		User:     "app:user@org",
		Password: "p@ss#w?rd:/% space",
		Host:     "db.internal",
		Port:     5432,
		Database: "second/context",
		SSLMode:  "verify-full",
	}
	got := cfg.ConnectionString()
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("url.Parse(%q) failed: %v", got, err)
	}
	if parsed.Scheme != "postgres" || parsed.Host != "db.internal:5432" {
		t.Fatalf("unexpected scheme/host: %s", got)
	}
	if parsed.User.Username() != cfg.User {
		t.Fatalf("username = %q, want %q", parsed.User.Username(), cfg.User)
	}
	password, ok := parsed.User.Password()
	if !ok || password != cfg.Password {
		t.Fatalf("password = %q (%t), want %q", password, ok, cfg.Password)
	}
	if strings.TrimPrefix(parsed.Path, "/") != cfg.Database {
		t.Fatalf("database = %q, want %q", parsed.Path, cfg.Database)
	}
	if parsed.Query().Get("sslmode") != "verify-full" {
		t.Fatalf("sslmode = %q", parsed.Query().Get("sslmode"))
	}

	ipv6 := PostgresConfig{User: "postgres", Host: "::1", Port: 5432, Database: "db", SSLMode: "disable"}
	if ipv6URI := ipv6.ConnectionString(); !strings.Contains(ipv6URI, "[::1]:5432") {
		t.Fatalf("expected bracketed IPv6 host, got %q", ipv6URI)
	}

	explicit := PostgresConfig{DSN: "postgres://custom@host/db"}
	if explicit.ConnectionString() != explicit.DSN {
		t.Fatalf("explicit DSN not preserved: %q", explicit.ConnectionString())
	}
}

func TestSanitizeErrorRedactsURLCredentials(t *testing.T) {
	secret := "s3cr#t-pw"
	rawErr := &url.Error{
		Op:  "parse",
		URL: "postgres://admin:" + secret + "@db.internal:5432/app?sslmode=disable",
		Err: errors.New("invalid port"),
	}
	sanitized := SanitizeError(rawErr)
	if strings.Contains(sanitized.Error(), secret) {
		t.Fatalf("sanitized error leaked password: %v", sanitized)
	}
	var urlErr *url.Error
	if !errors.As(sanitized, &urlErr) || strings.Contains(urlErr.URL, secret) {
		t.Fatalf("sanitized url.Error leaked secret: %#v", urlErr)
	}

	plain := errors.New("connect failed: postgres://user:" + secret + "@localhost:5432/db")
	sanitizedPlain := SanitizeError(plain)
	if strings.Contains(sanitizedPlain.Error(), secret) || !strings.Contains(sanitizedPlain.Error(), "[REDACTED]@localhost:5432/db") {
		t.Fatalf("unexpected redacted error: %v", sanitizedPlain)
	}
}

func stringPointer(value string) *string {
	return &value
}

func setOptionalEnv(t *testing.T, key string, value *string) {
	t.Helper()

	original, existed := os.LookupEnv(key)
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(key, original)
			return
		}
		_ = os.Unsetenv(key)
	})

	if value == nil {
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
		return
	}
	if err := os.Setenv(key, *value); err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
}
