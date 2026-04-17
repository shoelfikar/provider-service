package main

import (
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

func TestNewAdapters(t *testing.T) {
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
