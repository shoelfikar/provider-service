package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	"github.com/shoelfikar/payment-shared/kit/config"

	"github.com/shoelfikar/provider-service/internal/doku"
	"github.com/shoelfikar/provider-service/internal/midtrans"
	"github.com/shoelfikar/provider-service/internal/xendit"
)

// newAdapters returns the providers that have credentials. A live key is an
// error, also for a provider without an adapter.
func newAdapters() (map[commonv1.Provider]adapter, error) {
	key, err := config.XenditSecretKey()
	if err != nil {
		return nil, err
	}
	adapters := map[commonv1.Provider]adapter{commonv1.Provider_PROVIDER_XENDIT: xendit.New(xendit.Address, key)}
	const sandbox = "SB-Mid-server-"
	if key := os.Getenv("MIDTRANS_SECRET_KEY"); key != "" {
		if !strings.HasPrefix(key, sandbox) || key == sandbox {
			return nil, errors.New("MIDTRANS_SECRET_KEY is not a sandbox key, want prefix " + sandbox)
		}
		dana, err := midtransDANA()
		if err != nil {
			return nil, err
		}
		adapters[commonv1.Provider_PROVIDER_MIDTRANS] = midtrans.New(midtrans.Address, key, dana)
	}
	v, err := credentials("doku", "DOKU_CLIENT_ID", "DOKU_SECRET_KEY", "DOKU_PRIVATE_KEY")
	if err != nil {
		return nil, err
	}
	ids, err := credentials("QRIS at doku", "DOKU_QRIS_MERCHANT_ID", "DOKU_QRIS_TERMINAL_ID")
	if err != nil {
		return nil, err
	}
	if v != nil {
		ids = append(ids, "", "") // without them, both are empty
		if adapters[commonv1.Provider_PROVIDER_DOKU], err = doku.New(doku.Address, v[0], v[1], v[2], ids[0], ids[1]); err != nil {
			return nil, err
		}
	}
	return adapters, nil
}

// midtransDANA returns nil if there are no credentials for BI-SNAP. They do not
// show whether they are live, so only the address keeps us in the sandbox.
func midtransDANA() (*midtrans.DANA, error) {
	v, err := credentials("DANA at midtrans", "MIDTRANS_BI_SNAP_CLIENT_ID", "MIDTRANS_BI_SNAP_CLIENT_SECRET", "MIDTRANS_BI_SNAP_PARTNER_ID", "MIDTRANS_PRIVATE_KEY")
	if v == nil {
		return nil, err
	}
	return midtrans.NewDANA(midtrans.DANAAddress, v[0], v[1], v[2], v[3])
}

// credentials returns nil if none of the variables is set. A part of them is an
// error.
func credentials(what string, names ...string) ([]string, error) {
	var values, missing []string
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			values = append(values, v)
		} else {
			missing = append(missing, name)
		}
	}
	if len(values) > 0 && len(missing) > 0 {
		return nil, fmt.Errorf("%s also needs %s", what, strings.Join(missing, ", "))
	}
	return values, nil
}

// providerOrders reads PROVIDERS_QRIS and the same variable of every other
// method, such as "doku,xendit". A method without one only uses Xendit.
func providerOrders() (map[commonv1.Method][]commonv1.Provider, error) {
	orders := map[commonv1.Method][]commonv1.Provider{}
	for n, name := range commonv1.Method_name {
		if n == 0 {
			continue
		}
		m, env := commonv1.Method(n), "PROVIDERS_"+strings.TrimPrefix(name, "METHOD_")
		for v := range strings.SplitSeq(cmp.Or(os.Getenv(env), "xendit"), ",") {
			p := commonv1.Provider(commonv1.Provider_value["PROVIDER_"+strings.ToUpper(strings.TrimSpace(v))])
			if p == 0 || slices.Contains(orders[m], p) {
				return nil, fmt.Errorf("%s has %q, want xendit, midtrans or doku, each at most once", env, v)
			}
			orders[m] = append(orders[m], p)
		}
	}
	return orders, nil
}
