package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
)

func TestProviderOrders(t *testing.T) {
	for value, want := range map[string][]commonv1.Provider{
		"":                     {xenditID},
		"xendit":               {xenditID},
		"doku":                 {dokuID},
		"midtrans,xendit,doku": {midtransID, xenditID, dokuID},
		" Doku, xendit ":       {dokuID, xenditID},
	} {
		t.Setenv("PROVIDERS_VA", value)
		got, err := providerOrders()
		if err != nil || !slices.Equal(got[va], want) {
			t.Errorf("%q: got %v, %v", value, got[va], err)
		}
		if len(got) != 5 || !slices.Equal(got[qris], []commonv1.Provider{xenditID}) {
			t.Errorf("%q changed another method: %v", value, got)
		}
	}
	for _, bad := range []string{" ", "stripe", "unspecified", "xendit,", "xendit,xendit", "xendit;doku"} {
		t.Setenv("PROVIDERS_VA", bad)
		if got, err := providerOrders(); err == nil || !strings.Contains(err.Error(), "PROVIDERS_VA") {
			t.Errorf("%q: got %v, %v", bad, got, err)
		}
	}
}

// clearSNAP removes what the developer has in the environment.
func clearSNAP(t *testing.T) {
	for _, name := range []string{"MIDTRANS_BI_SNAP_CLIENT_ID", "MIDTRANS_BI_SNAP_CLIENT_SECRET", "MIDTRANS_BI_SNAP_PARTNER_ID", "MIDTRANS_PRIVATE_KEY",
		"DOKU_CLIENT_ID", "DOKU_SECRET_KEY", "DOKU_PRIVATE_KEY"} {
		t.Setenv(name, "")
	}
}

func privateKey(t *testing.T) string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

func TestDOKU(t *testing.T) {
	clearSNAP(t)
	good := privateKey(t)
	t.Setenv("XENDIT_SECRET_KEY", "xnd_development_topsecret")
	for _, tt := range []struct {
		name            string
		id, secret, key string
		doku            bool
		want            string // in the error
	}{
		{"nothing", "", "", "", false, ""},
		{"everything", "id", "topsecret", good, true, ""},
		{"no ID", "", "topsecret", good, false, "DOKU_CLIENT_ID"},
		{"no secret", "id", "", good, false, "DOKU_SECRET_KEY"},
		{"no key", "id", "topsecret", "", false, "DOKU_PRIVATE_KEY"},
		{"a broken key", "id", "topsecret", "topsecret!", false, "doku is not base64"},
	} {
		t.Setenv("DOKU_CLIENT_ID", tt.id)
		t.Setenv("DOKU_SECRET_KEY", tt.secret)
		t.Setenv("DOKU_PRIVATE_KEY", tt.key)
		got, err := newAdapters()
		if tt.want != "" {
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "topsecret") {
				t.Errorf("%s: got %v", tt.name, err)
			}
			continue
		}
		if err != nil || got[xenditID] == nil || (got[dokuID] != nil) != tt.doku {
			t.Errorf("%s: got %v, %v", tt.name, got, err)
		}
	}
}

func TestMidtransDANA(t *testing.T) {
	clearSNAP(t)
	good := privateKey(t)
	for _, tt := range []struct {
		name                string
		id, secret, partner string
		key                 string
		dana                bool
		want                string // in the error
	}{
		{"nothing", "", "", "", "", false, ""},
		{"everything", "id", "topsecret", "partner", good, true, ""},
		{"no key", "id", "topsecret", "partner", "", false, "MIDTRANS_PRIVATE_KEY"},
		{"no partner", "id", "topsecret", "", good, false, "MIDTRANS_BI_SNAP_PARTNER_ID"},
		{"a broken key", "id", "topsecret", "partner", "topsecret!", false, "base64"},
		{"another kind of key", "id", "topsecret", "partner", "dG9wc2VjcmV0", false, "PKCS #8"},
	} {
		t.Setenv("XENDIT_SECRET_KEY", "xnd_development_topsecret")
		t.Setenv("MIDTRANS_SECRET_KEY", "SB-Mid-server-topsecret")
		t.Setenv("MIDTRANS_BI_SNAP_CLIENT_ID", tt.id)
		t.Setenv("MIDTRANS_BI_SNAP_CLIENT_SECRET", tt.secret)
		t.Setenv("MIDTRANS_BI_SNAP_PARTNER_ID", tt.partner)
		t.Setenv("MIDTRANS_PRIVATE_KEY", tt.key)
		got, err := newAdapters()
		if tt.want != "" {
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "topsecret") {
				t.Errorf("%s: got %v", tt.name, err)
			}
			continue
		}
		if err != nil || got[midtransID].Supports(commonv1.Method_METHOD_DANA) != tt.dana || !got[midtransID].Supports(va) {
			t.Errorf("%s: got %v, %v", tt.name, got, err)
		}
	}
}

func TestNewAdapters(t *testing.T) {
	clearSNAP(t)
	for _, tt := range []struct {
		xendit, midtrans string
		ok               bool
	}{
		{"xnd_development_topsecret", "", true},
		{"xnd_development_topsecret", "SB-Mid-server-topsecret", true},
		{"xnd_development_topsecret", "Mid-server-topsecret", false},
		{"xnd_development_topsecret", "SB-Mid-server-", false},
		{"xnd_production_topsecret", "", false},
		{"", "SB-Mid-server-topsecret", false},
	} {
		t.Setenv("XENDIT_SECRET_KEY", tt.xendit)
		t.Setenv("MIDTRANS_SECRET_KEY", tt.midtrans)
		got, err := newAdapters()
		if (err == nil) != tt.ok || (got[xenditID] != nil) != tt.ok {
			t.Errorf("%+v: got %v, %v", tt, got, err)
		}
		if hasKey := tt.ok && tt.midtrans != ""; (got[midtransID] != nil) != hasKey {
			t.Errorf("%+v: got Midtrans %v", tt, got[midtransID])
		}
		if err != nil && strings.Contains(err.Error(), "topsecret") {
			t.Errorf("the error has the key: %v", err)
		}
	}
}
