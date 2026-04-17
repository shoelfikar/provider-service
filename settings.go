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
		adapters[commonv1.Provider_PROVIDER_MIDTRANS] = midtrans.New(midtrans.Address, key)
	}
	return adapters, nil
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
