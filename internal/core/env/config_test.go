// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package env

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// validBase returns a config that passes Validate with GitHub, AWS
// and auth all enabled. Each test mutates one field from here.
func validBase() *Config {
	return &Config{
		Server:   ServerConfig{PublicURL: "https://pacer.example.com"},
		GitHub:   GitHubConfig{AppID: 1, PrivateKeyPath: "/k.pem", WebhookSecret: "w", CallbackHMACSecret: "c"},
		Database: DatabaseConfig{Path: "pacer.db"},
		Auth: AuthConfig{
			JWTSecret: strings.Repeat("x", 32),
			Local:     AuthLocalConfig{Enabled: true, Email: "Ops@Example.com"},
		},
		Retention: RetentionConfig{AuditDays: 90, WebhookDays: 7, JobLogDays: 31},
	}
}

func TestValidate_HappyPath(t *testing.T) {
	c := validBase()
	if err := c.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if c.Auth.Local.Email != "ops@example.com" {
		t.Errorf("email not normalized: %q", c.Auth.Local.Email)
	}
}

func TestValidate_Rejections(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"aws disabled with github on", func(c *Config) { c.AWS.Disabled = true }, "aws.disabled requires github.disabled"},
		{"missing app id", func(c *Config) { c.GitHub.AppID = 0 }, "github.app_id"},
		{"missing public url", func(c *Config) { c.Server.PublicURL = "" }, "server.public_url required"},
		{"bare host public url", func(c *Config) { c.Server.PublicURL = "pacer.example.com" }, "server.public_url"},
		{"bad log level", func(c *Config) { c.Logging.Level = "warning" }, "logging.level"},
		{"bad log format", func(c *Config) { c.Logging.Format = "yaml" }, "logging.format"},
		{"missing db path", func(c *Config) { c.Database.Path = "" }, "database.path"},
		{"zero audit days", func(c *Config) { c.Retention.AuditDays = 0 }, "retention.audit_days"},
		{"negative queue wait", func(c *Config) { c.Alerts.QueueWaitMinutes = -1 }, "alerts.queue_wait_minutes"},
		{"zero job log days", func(c *Config) { c.Retention.JobLogDays = 0 }, "retention.job_log_days"},
		{"bad tls mode", func(c *Config) { c.Server.TLS.Mode = "magic" }, "server.tls.mode"},
		{"short jwt secret", func(c *Config) { c.Auth.JWTSecret = "short" }, "at least 32"},
		{"bad session ttl", func(c *Config) { c.Auth.SessionTTL = "soon" }, "auth.session_ttl"},
		{"no auth method", func(c *Config) { c.Auth.Local.Enabled = false }, "no method configured"},
		{"local without email", func(c *Config) { c.Auth.Local.Email = "" }, "auth.local.email"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validBase()
			tc.mut(c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestValidate_PublicURLTrailingSlashTrimmed(t *testing.T) {
	c := validBase()
	c.Server.PublicURL = "https://pacer.example.com/"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}

	if c.Server.PublicURL != "https://pacer.example.com" {
		t.Errorf("got %q", c.Server.PublicURL)
	}
}

func TestValidate_PublicURLOptionalWhenGitHubDisabled(t *testing.T) {
	c := validBase()
	c.GitHub.Disabled = true
	c.AWS.Disabled = true
	c.Server.PublicURL = ""
	if err := c.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidate_OIDCDisablesLocal(t *testing.T) {
	c := validBase()
	c.Auth.OIDC = AuthOIDCConfig{
		Enabled:      true,
		Issuer:       "https://idp.example.com",
		ClientID:     "id",
		ClientSecret: "s",
		RedirectURL:  "https://pacer.example.com/api/auth/oidc/callback",
	}
	err := c.Validate()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if c.Auth.Local.Enabled {
		t.Error("local auth should be auto-disabled when OIDC is enabled")
	}
}

// configKeys returns the dotted key and type of every Config leaf.
func configKeys(t reflect.Type, prefix string) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for f := range t.Fields() {
		key := prefix + f.Tag.Get("mapstructure")
		if f.Type.Kind() == reflect.Struct {
			maps.Copy(out, configKeys(f.Type, key+"."))
			continue
		}

		out[key] = f.Type
	}

	return out
}

func TestLoad_EveryKeyReadsEnvWithoutYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pacer.yaml")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	keys := configKeys(reflect.TypeFor[Config](), "")
	for key, typ := range keys {
		val := "a,b"
		switch typ.Kind() {
		case reflect.Bool, reflect.Pointer:
			val = "true"
		case reflect.Int, reflect.Int64:
			val = "42"
		}

		t.Setenv("PACER_"+strings.ToUpper(strings.ReplaceAll(key, ".", "_")), val)
	}

	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	for key := range keys {
		v := reflect.ValueOf(*c)
		for part := range strings.SplitSeq(key, ".") {
			v = v.FieldByIndex(fieldByTag(t, v.Type(), part))
		}

		var ok bool
		switch v.Kind() {
		case reflect.Bool:
			ok = v.Bool()
		case reflect.Pointer:
			ok = !v.IsNil() && v.Elem().Bool()
		case reflect.Int, reflect.Int64:
			ok = v.Int() == 42
		case reflect.Slice:
			ok = v.Len() == 2 && v.Index(0).String() == "a" && v.Index(1).String() == "b"
		default:
			ok = v.String() == "a,b"
		}

		if !ok {
			t.Errorf("%s: env value not applied, got %v", key, v)
		}
	}
}

func fieldByTag(t *testing.T, typ reflect.Type, tag string) []int {
	t.Helper()
	for f := range typ.Fields() {
		if f.Tag.Get("mapstructure") == tag {
			return f.Index
		}
	}

	t.Fatalf("no field tagged %q in %s", tag, typ)

	return nil
}

func TestLoad_UnsetEnvKeepsDefaultsAndYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pacer.yaml")
	yaml := "auth:\n  oidc:\n    allowed_domains: [yaml.example]\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(c.Auth.OIDC.AllowedDomains, []string{"yaml.example"}) {
		t.Errorf("allowed_domains = %q", c.Auth.OIDC.AllowedDomains)
	}

	if c.Server.Addr != ":3000" || c.Retention.AuditDays != 90 {
		t.Errorf("defaults lost: addr=%q audit_days=%d", c.Server.Addr, c.Retention.AuditDays)
	}

	if c.Auth.OIDC.RequireEmailVerified != nil {
		t.Error("require_email_verified must stay nil when unset")
	}
}

func TestLoad_BadEnvValueFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pacer.yaml")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PACER_GITHUB_APP_ID", "not-a-number")
	if _, err := Load(path); err == nil {
		t.Fatal("want an error for a non-numeric app_id")
	}
}

func TestValidate_RejectsExamplePlaceholders(t *testing.T) {
	b, err := os.ReadFile("../../../examples/kustomize/overlays/example/secret-env.yaml")
	if err != nil {
		t.Fatal(err)
	}

	found := 0
	for line := range strings.Lines(string(b)) {
		key, val, ok := strings.Cut(strings.TrimSpace(line), ": ")
		if !ok || !strings.HasPrefix(key, "PACER_") {
			continue
		}

		found++
		t.Run(key, func(t *testing.T) {
			c := validBase()
			switch key {
			case "PACER_AUTH_JWT_SECRET":
				c.Auth.JWTSecret = val
			case "PACER_GITHUB_WEBHOOK_SECRET":
				c.GitHub.WebhookSecret = val
			case "PACER_GITHUB_CALLBACK_HMAC_SECRET":
				c.GitHub.CallbackHMACSecret = val
			case "PACER_AUTH_LOCAL_PASSWORD":
				c.Auth.Local = AuthLocalConfig{Enabled: true, Email: "ops@example.com", Password: val}
			default:
				t.Fatalf("unhandled example secret %s", key)
			}

			if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "example placeholder") {
				t.Fatalf("want a placeholder error, got %v", err)
			}
		})
	}

	if found == 0 {
		t.Fatal("no PACER_ secrets found in the example overlay")
	}
}

func TestValidate_LocalPassword(t *testing.T) {
	for name, tc := range map[string]struct {
		password string
		ok       bool
	}{
		"not set":   {"", true},
		"good":      {"correct horse battery", true},
		"too short": {"short", false},
		"too long":  {strings.Repeat("x", 73), false},
	} {
		c := validBase()
		c.Auth.Local = AuthLocalConfig{Enabled: true, Email: "ops@example.com", Password: tc.password}
		if err := c.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: ok=%v err=%v", name, tc.ok, err)
		}
	}
}
