//go:build oci

package main

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"

	"github.com/godror/godror"
)

func driverName() string {
	return "godror(OCI)"
}

func isSSLTrue(v string) bool {
	switch strings.ToUpper(strings.TrimSpace(v)) {
	case "TRUE", "ENABLE", "ENABLED", "1", "YES":
		return true
	default:
		return false
	}
}

func buildGodrorConnectString(cfg connConfig) string {
	protocol := "TCP"
	if isSSLTrue(cfg.SSL) {
		protocol = "TCPS"
	}
	targetKey := "SERVICE_NAME"
	targetVal := cfg.Service
	if targetVal == "" && cfg.SID != "" {
		targetKey = "SID"
		targetVal = cfg.SID
	}
	return fmt.Sprintf(
		"(DESCRIPTION=(ADDRESS=(PROTOCOL=%s)(HOST=%s)(PORT=%d))(CONNECT_DATA=(%s=%s)))",
		protocol, cfg.Host, cfg.Port, targetKey, targetVal,
	)
}

func openOracleDB(cfg connConfig) (*sql.DB, error) {
	var params godror.ConnectionParams
	if cfg.DSN != "" {
		parsed, err := godror.ParseDSN(cfg.DSN)
		if err != nil {
			params.ConnectString = cfg.DSN
		} else {
			params = parsed
		}
	} else {
		params.Username = cfg.User
		params.Password = godror.NewPassword(cfg.Password)
		params.ConnectString = buildGodrorConnectString(cfg)
		params.ConfigDir = cfg.Wallet
		params.StandaloneConnection = godror.Bool(true)
	}
	if !params.StandaloneConnection.Valid {
		params.StandaloneConnection = godror.Bool(true)
	}
	return sql.OpenDB(godror.NewConnector(params)), nil
}

func driverQueryArgs(prefetchRows int) []any {
	return []any{
		godror.FetchArraySize(prefetchRows),
		godror.PrefetchCount(prefetchRows + 1),
	}
}

func driverNamedQueryArgs(prefetchRows int) []driver.NamedValue {
	return []driver.NamedValue{
		{Value: godror.FetchArraySize(prefetchRows)},
		{Value: godror.PrefetchCount(prefetchRows + 1)},
	}
}
