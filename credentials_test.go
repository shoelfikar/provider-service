package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	"github.com/shoelfikar/payment-shared/kit/db"
)

func newKey() string {
	raw := make([]byte, 32)
	rand.Read(raw)
	return base64.StdEncoding.EncodeToString(raw)
}

func TestNewVault(t *testing.T) {
	for _, key := range []string{"", "topsecret", "dG9wc2VjcmV0", strings.Repeat("a", 32), newKey() + "AAAA", newKey()[:43]} {
		if _, err := newVault(nil, key); err == nil || strings.Contains(err.Error(), "topsecret") {
			t.Errorf("%q: %v", key, err)
		}
	}
	if _, err := newVault(nil, newKey()); err != nil {
		t.Error(err)
	}
}

// database needs Docker. The test is skipped only if there is none and
// DOCKER_HOST does not ask for one.
func database(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if os.Getenv("DOCKER_HOST") == "" {
		testcontainers.SkipIfProviderIsNotHealthy(t)
	}
	c, err := postgres.Run(t.Context(), "postgres:17.5-alpine", postgres.BasicWaitStrategies(), testcontainers.WithCmdArgs("-c", "fsync=off"))
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	address, err := c.ConnectionString(t.Context(), "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_URL", address)
	pool, err := db.Open(t.Context(), migrations)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestCredentials(t *testing.T) {
	pool := database(t)

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	type env = map[string]string
	key := newKey()
	// start does what the service does when it starts, or what the command does.
	start := func(t *testing.T, key string, in env, replace bool) (adapters, []string, error) {
		t.Helper()
		logs.Reset()
		v, err := newVault(pool, key)
		if err != nil {
			t.Fatal(err)
		}
		a, stored, err := v.adapters(t.Context(), func(name string) string { return in[name] }, replace)
		for name, value := range in {
			if strings.Contains(fmt.Sprint(err)+logs.String(), value) {
				t.Errorf("an error or a log has %s", name)
			}
		}
		return a, stored, err
	}
	// uses tells whether the adapter of a provider has this credential.
	uses := func(a any, value string) bool { return a != nil && strings.Contains(fmt.Sprintf("%+v", a), value) }
	empty := func(t *testing.T) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), `TRUNCATE provider_credentials`); err != nil {
			t.Fatal(err)
		}
	}
	xendit := env{"XENDIT_SECRET_KEY": "xnd_development_first"}
	other := env{"XENDIT_SECRET_KEY": "xnd_development_second"}
	all := env{
		"XENDIT_SECRET_KEY": "xnd_development_first", "MIDTRANS_SECRET_KEY": "SB-Mid-server-first",
		"MIDTRANS_BI_SNAP_CLIENT_ID": "snap-client", "MIDTRANS_BI_SNAP_CLIENT_SECRET": "snap-secret", "MIDTRANS_BI_SNAP_PARTNER_ID": "snap-partner", "MIDTRANS_PRIVATE_KEY": privateKey(t),
		"DOKU_CLIENT_ID": "doku-client", "DOKU_SECRET_KEY": "doku-secret", "DOKU_PRIVATE_KEY": privateKey(t), "DOKU_QRIS_MERCHANT_ID": "doku-merchant", "DOKU_QRIS_TERMINAL_ID": "doku-terminal",
	}

	t.Run("the database has no credential that can be read", func(t *testing.T) {
		empty(t)
		if _, stored, err := start(t, key, all, false); err != nil || !slices.Equal(stored, []string{"DOKU", "MIDTRANS", "XENDIT"}) {
			t.Fatal(stored, err)
		}
		var text string
		var rows int
		if err := pool.QueryRow(t.Context(), `SELECT string_agg(c::text, ' '), count(*) FROM provider_credentials c`).Scan(&text, &rows); err != nil || rows != 3 {
			t.Fatal(rows, err)
		}
		for name, value := range all {
			for _, form := range []string{value, hex.EncodeToString([]byte(value)), hex.EncodeToString([]byte(base64.StdEncoding.EncodeToString([]byte(value)))), hex.EncodeToString([]byte(name))} {
				if strings.Contains(text, form) {
					t.Errorf("the database shows %s", name)
				}
			}
		}
		// Only the database has them now.
		a, stored, err := start(t, key, nil, false)
		if err != nil || stored != nil || len(a) != 3 || logs.Len() > 0 {
			t.Fatal(a, stored, err, logs.String())
		}
		for provider, value := range map[string]string{"XENDIT": "first", "MIDTRANS": "SB-Mid-server-first", "DOKU": "merchantID:doku-merchant terminalID:doku-terminal"} {
			if id := map[string]any{"XENDIT": a[xenditID], "MIDTRANS": a[midtransID], "DOKU": a[dokuID]}[provider]; !uses(id, value) {
				t.Errorf("%s does not use its credentials", provider)
			}
		}
		if !a[midtransID].Supports(commonv1.Method_METHOD_DANA) {
			t.Error("DANA at Midtrans got lost")
		}
	})

	t.Run("the audit log has the names and no values", func(t *testing.T) {
		empty(t)
		if _, err := pool.Exec(t.Context(), `TRUNCATE audit_logs`); err != nil {
			t.Fatal(err)
		}
		lost := newKey()
		for _, step := range []struct {
			key     string
			in      env
			replace bool
			want    string // of the newest entry, or empty for no new one
		}{
			{key, xendit, false, "XENDIT: XENDIT_SECRET_KEY added"},
			{key, xendit, false, ""},
			{key, other, false, ""}, // only a warning
			{key, xendit, true, ""},
			{key, other, true, "XENDIT: XENDIT_SECRET_KEY replaced"},
			{key, env{"DOKU_CLIENT_ID": "doku-client", "DOKU_SECRET_KEY": "doku-secret", "DOKU_PRIVATE_KEY": all["DOKU_PRIVATE_KEY"], "DOKU_QRIS_MERCHANT_ID": "doku-merchant", "DOKU_QRIS_TERMINAL_ID": "doku-terminal"}, true,
				"DOKU: DOKU_CLIENT_ID added, DOKU_SECRET_KEY added, DOKU_PRIVATE_KEY added, DOKU_QRIS_MERCHANT_ID added, DOKU_QRIS_TERMINAL_ID added"},
			{key, env{"DOKU_CLIENT_ID": "doku-client", "DOKU_SECRET_KEY": "doku-second", "DOKU_PRIVATE_KEY": all["DOKU_PRIVATE_KEY"]}, true,
				"DOKU: DOKU_CLIENT_ID kept, DOKU_SECRET_KEY replaced, DOKU_PRIVATE_KEY kept, DOKU_QRIS_MERCHANT_ID removed, DOKU_QRIS_TERMINAL_ID removed"},
			{lost, env{"DOKU_CLIENT_ID": "doku-client", "DOKU_SECRET_KEY": "doku-second", "DOKU_PRIVATE_KEY": all["DOKU_PRIVATE_KEY"], "XENDIT_SECRET_KEY": "xnd_development_first"}, true, "XENDIT: XENDIT_SECRET_KEY stored"},
		} {
			before, _, err := routes{pool}.auditLogs(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := start(t, step.key, step.in, step.replace); err != nil {
				t.Fatal(err)
			}
			after, _, err := routes{pool}.auditLogs(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if len(after) > len(before) {
				change := after[0].GetCredentials()
				var parts []string
				for _, c := range change.GetCredentials() {
					parts = append(parts, c.GetName()+" "+strings.ToLower(strings.TrimPrefix(c.GetAction().String(), "CREDENTIAL_ACTION_")))
				}
				got = strings.TrimPrefix(change.GetProvider().String(), "PROVIDER_") + ": " + strings.Join(parts, ", ")
				if after[0].GetAdminId() != "" {
					t.Error("no admin did this")
				}
			}
			if got != step.want {
				t.Errorf("got %q, want %q", got, step.want)
			}
		}
		var text string
		if err := pool.QueryRow(t.Context(), `SELECT string_agg(entry::text, ' ') FROM audit_logs`).Scan(&text); err != nil {
			t.Fatal(err)
		}
		for name, value := range all {
			if strings.Contains(text, value) || strings.Contains(text, base64.StdEncoding.EncodeToString([]byte(value))) {
				t.Errorf("the audit log has %s", name)
			}
		}
		if strings.Contains(text, "second") {
			t.Error("the audit log has a new value")
		}
	})

	t.Run("the same credentials never look the same", func(t *testing.T) {
		v, err := newVault(pool, key)
		if err != nil {
			t.Fatal(err)
		}
		one, _ := v.seal("XENDIT", xendit)
		two, _ := v.seal("XENDIT", xendit)
		if bytes.Equal(one, two) || bytes.Equal(one[:12], two[:12]) {
			t.Error("the nonce repeats")
		}
	})

	t.Run("the environment does not replace what is stored", func(t *testing.T) {
		empty(t)
		start(t, key, xendit, false)
		a, stored, err := start(t, key, other, false)
		if err != nil || stored != nil || !uses(a[xenditID], "first") || uses(a[xenditID], "second") {
			t.Errorf("%v %v", stored, err)
		}
		if !strings.Contains(logs.String(), "provider=XENDIT") || !strings.Contains(logs.String(), "level=WARN") {
			t.Errorf("no warning: %s", logs.String())
		}
		if start(t, key, xendit, false); logs.Len() > 0 {
			t.Errorf("a warning for the same credentials: %s", logs.String())
		}
	})

	t.Run("a provider that comes later is added", func(t *testing.T) {
		empty(t)
		start(t, key, xendit, false)
		a, stored, err := start(t, key, all, false)
		if err != nil || !slices.Equal(stored, []string{"DOKU", "MIDTRANS"}) || len(a) != 3 {
			t.Error(stored, err)
		}
	})

	t.Run("the command replaces the providers of the environment", func(t *testing.T) {
		empty(t)
		start(t, key, all, false)
		if a, stored, err := start(t, key, other, true); err != nil || !slices.Equal(stored, []string{"XENDIT"}) || len(a) != 3 {
			t.Fatal(stored, err)
		}
		if a, _, err := start(t, key, nil, false); err != nil || !uses(a[xenditID], "second") || !uses(a[midtransID], "SB-Mid-server-first") {
			t.Error(err)
		}
		if _, _, err := start(t, key, nil, true); err == nil {
			t.Error("the command stored nothing without an error")
		}
	})

	t.Run("bad credentials are not stored", func(t *testing.T) {
		empty(t)
		start(t, key, xendit, false)
		for name, in := range map[string]env{
			"a live key":         {"XENDIT_SECRET_KEY": "xnd_production_bad"},
			"a live key of snap": {"MIDTRANS_SECRET_KEY": "Mid-server-bad"},
			"a part of DOKU":     {"XENDIT_SECRET_KEY": "xnd_development_second", "DOKU_CLIENT_ID": "doku-client"},
		} {
			if _, _, err := start(t, key, in, true); err == nil {
				t.Errorf("%s was accepted", name)
			}
		}
		if a, _, err := start(t, key, nil, false); err != nil || len(a) != 1 || !uses(a[xenditID], "first") {
			t.Error(a, err)
		}
	})

	t.Run("another key cannot read them", func(t *testing.T) {
		empty(t)
		start(t, key, xendit, false)
		lost := newKey()
		if a, _, err := start(t, lost, xendit, false); a != nil || err == nil || !strings.Contains(err.Error(), "CREDENTIALS_KEY") {
			t.Errorf("%v %v", a, err)
		}
		// The command is the way out after the key got lost.
		if _, _, err := start(t, lost, other, true); err != nil {
			t.Error(err)
		}
		if a, _, err := start(t, lost, nil, false); err != nil || !uses(a[xenditID], "second") {
			t.Error(err)
		}
	})

	t.Run("a changed row is refused", func(t *testing.T) {
		for name, change := range map[string]string{
			"another provider": `UPDATE provider_credentials SET provider = 'MIDTRANS' WHERE provider = 'XENDIT'`,
			"another byte":     `UPDATE provider_credentials SET sealed = set_byte(sealed, 20, get_byte(sealed, 20) # 1)`,
			"too short":        `UPDATE provider_credentials SET sealed = '\x00'`,
		} {
			empty(t)
			start(t, key, xendit, false)
			if _, err := pool.Exec(t.Context(), change); err != nil {
				t.Fatal(err)
			}
			if a, _, err := start(t, key, nil, false); a != nil || err == nil || !strings.Contains(err.Error(), "the row was changed") {
				t.Errorf("%s: %v %v", name, a, err)
			}
		}
	})

	t.Run("nothing anywhere", func(t *testing.T) {
		empty(t)
		if _, _, err := start(t, key, nil, false); err == nil || !strings.Contains(err.Error(), "XENDIT_SECRET_KEY is empty") {
			t.Error(err)
		}
	})
}
