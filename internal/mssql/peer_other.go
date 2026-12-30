//go:build !windows

package mssql

import (
	"context"
	"database/sql"
)

// SQL Server backups run on Windows, see peer_windows.go.
func checkInstance(context.Context, string) error { return nil }

func openDB(host, _ string) (*sql.DB, error) { return sql.Open("sqlserver", dsn(host)) }
