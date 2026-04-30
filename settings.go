package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"

	"github.com/shoelfikar/provider-service/internal/doku"
	"github.com/shoelfikar/provider-service/internal/midtrans"
	"github.com/shoelfikar/provider-service/internal/xendit"
)

type adapters = map[commonv1.Provider]adapter

// newAdapters returns the providers that have credentials. A live key is an
// error.
func newAdapters(get func(string) string) (adapters, error) {
	key := get("XENDIT_SECRET_KEY")
	if err := sandboxKey("XENDIT_SECRET_KEY", key, "xnd_development_"); err != nil {
		return nil, err
	}
	adapters := adapters{commonv1.Provider_PROVIDER_XENDIT: xendit.New(xendit.Address, key)}
	if key := get("MIDTRANS_SECRET_KEY"); key != "" {
		if err := sandboxKey("MIDTRANS_SECRET_KEY", key, "SB-Mid-server-"); err != nil {
			return nil, err
		}
		dana, err := midtransDANA(get)
		if err != nil {
			return nil, err
		}
		adapters[commonv1.Provider_PROVIDER_MIDTRANS] = midtrans.New(midtrans.Address, key, dana)
	}
	v, err := credentials(get, "doku", "DOKU_CLIENT_ID", "DOKU_SECRET_KEY", "DOKU_PRIVATE_KEY")
	if err != nil {
		return nil, err
	}
	ids, err := credentials(get, "QRIS at doku", "DOKU_QRIS_MERCHANT_ID", "DOKU_QRIS_TERMINAL_ID")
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

// sandboxKey accepts only the known prefix instead of refusing that of live keys,
// so that a new live format is refused too. The error never has the key.
func sandboxKey(name, key, prefix string) error {
	switch {
	case key == "":
		return errors.New(name + " is empty")
	case !strings.HasPrefix(key, prefix) || key == prefix:
		return errors.New(name + " is not a sandbox key, want prefix " + prefix)
	}
	return nil
}

// midtransDANA returns nil if there are no credentials for BI-SNAP. They do not
// show whether they are live, so only the address keeps us in the sandbox.
func midtransDANA(get func(string) string) (*midtrans.DANA, error) {
	v, err := credentials(get, "DANA at midtrans", "MIDTRANS_BI_SNAP_CLIENT_ID", "MIDTRANS_BI_SNAP_CLIENT_SECRET", "MIDTRANS_BI_SNAP_PARTNER_ID", "MIDTRANS_PRIVATE_KEY")
	if v == nil {
		return nil, err
	}
	return midtrans.NewDANA(midtrans.DANAAddress, v[0], v[1], v[2], v[3])
}

// credentials returns nil if none of the variables is set. A part of them is an
// error.
func credentials(get func(string) string, what string, names ...string) ([]string, error) {
	var values, missing []string
	for _, name := range names {
		if v := get(name); v != "" {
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
// method, such as "doku,xendit". A method without one only uses Xendit. The
// database counts after the first start.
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
