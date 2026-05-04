package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// credentialNames has the variables of each provider, by its name in the
// database.
var credentialNames = map[string][]string{
	"XENDIT":   {"XENDIT_SECRET_KEY"},
	"MIDTRANS": {"MIDTRANS_SECRET_KEY", "MIDTRANS_BI_SNAP_CLIENT_ID", "MIDTRANS_BI_SNAP_CLIENT_SECRET", "MIDTRANS_BI_SNAP_PARTNER_ID", "MIDTRANS_PRIVATE_KEY"},
	"DOKU":     {"DOKU_CLIENT_ID", "DOKU_SECRET_KEY", "DOKU_PRIVATE_KEY", "DOKU_QRIS_MERCHANT_ID", "DOKU_QRIS_TERMINAL_ID"},
}

// vault keeps the credentials of the providers in the database. Without the key,
// they cannot be read from there.
type vault struct {
	db   *pgxpool.Pool
	aead cipher.AEAD
}

func newVault(db *pgxpool.Pool, key string) (*vault, error) {
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("CREDENTIALS_KEY must be 32 bytes in base64, such as from: openssl rand -base64 32")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	return &vault{db, aead}, err
}

// seal also signs the name of the provider, so that a row is worth nothing under
// another one.
func (v *vault) seal(provider string, values map[string]string) ([]byte, error) {
	plain, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	return v.aead.Seal(nil, nil, plain, []byte(provider)), nil
}

func (v *vault) open(provider string, sealed []byte) (map[string]string, error) {
	plain, err := v.aead.Open(nil, nil, sealed, []byte(provider))
	if err != nil {
		return nil, fmt.Errorf("cannot read the stored credentials of %s: CREDENTIALS_KEY is not the key that stored them, or the row was changed", provider)
	}
	var values map[string]string
	err = json.Unmarshal(plain, &values)
	return values, err
}

// credentialsChange tells what happened to each credential, but never its value. It
// is nil if they are all the same. lost means that nobody can read the old ones.
func credentialsChange(provider string, old, fresh map[string]string, lost bool) *providerv1.CredentialsChange {
	change, same := &providerv1.CredentialsChange{Provider: commonv1.Provider(commonv1.Provider_value["PROVIDER_"+provider])}, true
	for _, name := range credentialNames[provider] {
		var action providerv1.CredentialAction
		switch was, is := old[name], fresh[name]; {
		case was == is && is == "":
			continue
		case was == is:
			action = providerv1.CredentialAction_CREDENTIAL_ACTION_KEPT
		case lost:
			action = providerv1.CredentialAction_CREDENTIAL_ACTION_STORED
		case was == "":
			action = providerv1.CredentialAction_CREDENTIAL_ACTION_ADDED
		case is == "":
			action = providerv1.CredentialAction_CREDENTIAL_ACTION_REMOVED
		default:
			action = providerv1.CredentialAction_CREDENTIAL_ACTION_REPLACED
		}
		same = same && action == providerv1.CredentialAction_CREDENTIAL_ACTION_KEPT
		change.Credentials = append(change.Credentials, &providerv1.CredentialChange{Name: name, Action: action})
	}
	if same {
		return nil
	}
	return change
}

// adapters returns the providers that have credentials. A provider that is not in
// the database yet gets those of env. After that, the database counts, and env
// only replaces it with replace. Nothing is stored if a provider refuses its
// credentials.
func (v *vault) adapters(ctx context.Context, env func(string) string, replace bool) (adapters adapters, stored []string, err error) {
	all, fresh := map[string]map[string]string{}, map[string]map[string]string{}
	for provider, names := range credentialNames {
		values := map[string]string{}
		for _, name := range names {
			if value := env(name); value != "" {
				values[name] = value
			}
		}
		if len(values) > 0 {
			fresh[provider] = values
		}
	}
	if replace && len(fresh) == 0 {
		return nil, nil, errors.New("the environment has no credentials to store")
	}
	rows, err := v.db.Query(ctx, `SELECT provider, sealed FROM provider_credentials`)
	if err != nil {
		return nil, nil, err
	}
	// What the command replaces, for the audit log.
	old, lost := map[string]map[string]string{}, map[string]bool{}
	var provider string
	var sealed []byte
	if _, err := pgx.ForEachRow(rows, []any{&provider, &sealed}, func() error {
		values, err := v.open(provider, sealed)
		if replace && fresh[provider] != nil {
			// What is replaced may be from a key that is lost.
			old[provider], lost[provider] = values, err != nil
			return nil
		}
		if err != nil {
			return err
		}
		if fresh[provider] != nil && !maps.Equal(fresh[provider], values) {
			slog.WarnContext(ctx, "the environment has other credentials than the database, and they are not used. To store them, run: provider-service credentials store", "provider", provider)
		}
		delete(fresh, provider)
		all[provider] = values
		return nil
	}); err != nil {
		return nil, nil, err
	}
	maps.Copy(all, fresh)
	// The names of two providers are never the same.
	if adapters, err = newAdapters(func(name string) string {
		provider, _, _ := strings.Cut(name, "_")
		return all[provider][name]
	}); err != nil {
		return nil, nil, err
	}
	stored = slices.Sorted(maps.Keys(fresh))
	return adapters, stored, pgx.BeginFunc(ctx, v.db, func(tx pgx.Tx) error {
		for _, provider := range stored {
			sealed, err := v.seal(provider, fresh[provider])
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO provider_credentials (provider, sealed) VALUES ($1, $2)
				ON CONFLICT (provider) DO UPDATE SET sealed = excluded.sealed, updated_at = now()`, provider, sealed); err != nil {
				return err
			}
			if change := credentialsChange(provider, old[provider], fresh[provider], lost[provider]); change != nil {
				if err := audit(ctx, tx, &providerv1.AuditLog{Change: &providerv1.AuditLog_Credentials{Credentials: change}}); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
