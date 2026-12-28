package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/tursodatabase/libsql-client-go/libsql"
)

// OpenLibSQL opens separate read and write pools to a remote libSQL server.
// A libSQL store is remote-only and does not create a local database file.
func OpenLibSQL(databaseURL, token string, pool PoolConfig) (*Store, error) {
	dsn, authToken, err := libSQLDSN(databaseURL, token)
	if err != nil {
		return nil, err
	}
	if pool.MaxOpen <= 0 {
		pool.MaxOpen = 25
	}
	if pool.MaxIdle < 0 || pool.MaxIdle > pool.MaxOpen {
		pool.MaxIdle = 5
	}
	if pool.MaxIdle == 0 {
		pool.MaxIdle = 5
	}
	if pool.MaxLifetime <= 0 {
		pool.MaxLifetime = 5 * time.Minute
	}
	if pool.MaxIdleTime <= 0 {
		pool.MaxIdleTime = time.Minute
	}

	connector, err := libsql.NewConnector(dsn, libsql.WithAuthToken(authToken))
	if err != nil {
		return nil, fmt.Errorf("create libSQL connector: %w", err)
	}
	prefixed := debugConnector{Connector: prefixedConnector{connector: connector}}
	writeDB := sql.OpenDB(prefixed)
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	writeDB.SetConnMaxLifetime(0)
	writeDB.SetConnMaxIdleTime(0)
	readConnector, err := libsql.NewConnector(dsn, libsql.WithAuthToken(authToken))
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("create libSQL reader connector: %w", err)
	}
	readDB := sql.OpenDB(debugConnector{Connector: prefixedConnector{connector: readConnector, readOnly: true}})
	readDB.SetMaxOpenConns(pool.MaxOpen)
	readDB.SetMaxIdleConns(pool.MaxIdle)
	readDB.SetConnMaxLifetime(pool.MaxLifetime)
	readDB.SetConnMaxIdleTime(pool.MaxIdleTime)

	store := &Store{writeDB: writeDB, readDB: readDB, remote: true, dialect: dialectLibSQL}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := writeDB.PingContext(ctx); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("ping libSQL writer: %w", err)
	}
	if err := readDB.PingContext(ctx); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("ping libSQL reader: %w", err)
	}
	return store, nil
}

func libSQLDSN(databaseURL, token string) (string, string, error) {
	value := strings.TrimSpace(databaseURL)
	if value == "" {
		return "", "", errors.New("libSQL driver requires a remote URL")
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", "", errors.New("libSQL URL is invalid")
	}
	if parsed.Host == "" || parsed.User != nil || (parsed.Scheme != "libsql" && parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", "", errors.New("libSQL URL must use libsql://, https:// or permitted private-network http:// and must not include user information")
	}
	if parsed.Scheme == "http" {
		if err := validatePrivateLibSQLHTTPHost(parsed.Hostname()); err != nil {
			return "", "", err
		}
	}
	query := parsed.Query()
	if token == "" {
		for _, name := range []string{"authToken", "auth_token", "jwt"} {
			if token = query.Get(name); token != "" {
				break
			}
		}
	}
	if token == "" {
		return "", "", errors.New("libSQL driver requires an auth token")
	}
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	return parsed.String(), token, nil
}

func validatePrivateLibSQLHTTPHost(host string) error {
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsPrivate() || ip.IsLoopback() {
			return nil
		}
		return errors.New("libSQL http:// requires a loopback or private-network host")
	}
	if strings.TrimSpace(host) == "" {
		return errors.New("libSQL http:// requires a loopback or private-network host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addresses) == 0 {
		return errors.New("libSQL http:// host could not be verified as private")
	}
	for _, address := range addresses {
		if !address.IP.IsPrivate() && !address.IP.IsLoopback() {
			return errors.New("libSQL http:// requires every resolved address to be loopback or private")
		}
	}
	return nil
}
