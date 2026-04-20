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

func TestMidtransDANA(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	good := base64.StdEncoding.EncodeToString(der)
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
	for _, name := range []string{"CLIENT_ID", "CLIENT_SECRET", "PARTNER_ID"} {
		t.Setenv("MIDTRANS_BI_SNAP_"+name, "")
	}
	t.Setenv("MIDTRANS_PRIVATE_KEY", "")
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
