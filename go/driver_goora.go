//go:build !oci

package main

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	go_ora "github.com/sijms/go-ora/v2"
)

func driverName() string {
	return "go-ora"
}

func buildGoOraDSN(cfg connConfig) (string, error) {
	if cfg.PrefetchRows > 65535 {
		return "", fmt.Errorf("invalid ORACLE_PREFETCH_ROWS %d: go-ora supports at most 65535 (or build with -tags oci)", cfg.PrefetchRows)
	}

	if cfg.DSN != "" {
		if !strings.HasPrefix(strings.ToLower(cfg.DSN), "oracle://") {
			return cfg.DSN, nil
		}
		u, err := url.Parse(cfg.DSN)
		if err != nil {
			return "", fmt.Errorf("invalid ORACLE_DSN: %w", err)
		}
		q := u.Query()
		if cfg.PrefetchRowsExplicit || !hasQueryKeyFold(q, "PREFETCH_ROWS") {
			setQueryKeyFold(q, "PREFETCH_ROWS", strconv.Itoa(cfg.PrefetchRows))
		}
		if cfg.LobFetch != "" {
			setQueryKeyFold(q, "LOB FETCH", cfg.LobFetch)
		}
		u.RawQuery = q.Encode()
		return u.String(), nil
	}

	urlOptions := map[string]string{
		"PREFETCH_ROWS": strconv.Itoa(cfg.PrefetchRows),
	}
	if cfg.Service == "" && cfg.SID != "" {
		urlOptions["SID"] = cfg.SID
	}
	if cfg.SSL != "" {
		urlOptions["SSL"] = cfg.SSL
	}
	if cfg.SSLVerify != "" {
		urlOptions["SSL VERIFY"] = cfg.SSLVerify
	}
	if cfg.Wallet != "" {
		urlOptions["WALLET"] = cfg.Wallet
	}
	if cfg.WalletPassword != "" {
		urlOptions["WALLET PASSWORD"] = cfg.WalletPassword
	}
	if cfg.LobFetch != "" {
		urlOptions["LOB FETCH"] = cfg.LobFetch
	}

	return go_ora.BuildUrl(cfg.Host, cfg.Port, cfg.Service, cfg.User, cfg.Password, urlOptions), nil
}

func hasQueryKeyFold(q url.Values, target string) bool {
	for k := range q {
		if strings.EqualFold(k, target) {
			return true
		}
	}
	return false
}

func setQueryKeyFold(q url.Values, key, val string) {
	for k := range q {
		if strings.EqualFold(k, key) {
			q.Del(k)
		}
	}
	q.Set(key, val)
}

func openOracleDB(cfg connConfig) (*sql.DB, error) {
	dsn, err := buildGoOraDSN(cfg)
	if err != nil {
		return nil, err
	}
	return sql.Open("oracle", dsn)
}

func driverQueryArgs(_ int) []any {
	return nil
}

func driverNamedQueryArgs(_ int) []driver.NamedValue {
	return nil
}
