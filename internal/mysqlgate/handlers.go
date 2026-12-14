package mysqlgate

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"mysql-access/internal/config"
)

// metadataTimeout bounds the list and describe queries: requests are served one
// at a time, so a hung query would block all of them.
const metadataTimeout = 15 * time.Second

// handleListDatabases lists the user databases with their size.
func handleListDatabases(conn *sql.DB, a *config.Alias) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	defer cancel()

	rows, err := conn.QueryContext(ctx, `
		SELECT s.SCHEMA_NAME,
		       COALESCE(SUM(t.DATA_LENGTH + t.INDEX_LENGTH), 0) AS size_bytes
		FROM information_schema.SCHEMATA s
		LEFT JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = s.SCHEMA_NAME
		WHERE s.SCHEMA_NAME NOT IN ('mysql', 'sys', 'information_schema', 'performance_schema')
		GROUP BY s.SCHEMA_NAME
		ORDER BY s.SCHEMA_NAME`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type DatabaseItem struct {
		Name      string `json:"database"`
		SizeBytes int64  `json:"size_bytes"`
		IsDefault bool   `json:"is_default,omitempty"`
	}
	var dbs []DatabaseItem
	for rows.Next() {
		var item DatabaseItem
		var size sql.NullFloat64
		if err := rows.Scan(&item.Name, &size); err != nil {
			return nil, fmt.Errorf("scan database row: %w", err)
		}
		item.SizeBytes = int64(size.Float64)
		item.IsDefault = item.Name == a.Database
		dbs = append(dbs, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{
		"alias":            a.Name,
		"default_database": a.Database,
		"count":            len(dbs),
		"databases":        dbs,
		"hint":             "Pass any of these names as the 'database' argument to the other tools.",
	}, nil
}

// handleListTables lists the tables and views of a database.
func handleListTables(conn *sql.DB, alias, dbName string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	defer cancel()

	rows, err := conn.QueryContext(ctx, `
		SELECT TABLE_NAME, TABLE_TYPE
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ?
		ORDER BY TABLE_NAME`, dbName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type TableItem struct {
		Name string `json:"table_name"`
		Type string `json:"table_type"`
	}
	var tables []TableItem
	for rows.Next() {
		var item TableItem
		if err := rows.Scan(&item.Name, &item.Type); err != nil {
			return nil, fmt.Errorf("scan table row: %w", err)
		}
		tables = append(tables, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"alias": alias, "database": dbName, "count": len(tables), "tables": tables}, nil
}

// handleDescribeTable returns the columns of a table.
func handleDescribeTable(conn *sql.DB, alias, dbName, table string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	defer cancel()

	rows, err := conn.QueryContext(ctx, `
		SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_DEFAULT,
		       CHARACTER_MAXIMUM_LENGTH, COLUMN_KEY
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
		ORDER BY ORDINAL_POSITION`, dbName, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type ColumnInfo struct {
		Name         string  `json:"column_name"`
		Type         string  `json:"data_type"`
		IsNullable   string  `json:"is_nullable"`
		Default      *string `json:"column_default"`
		MaxLength    *int64  `json:"max_length,omitempty"`
		IsPrimaryKey bool    `json:"is_primary_key"`
	}
	var cols []ColumnInfo
	for rows.Next() {
		var c ColumnInfo
		var def sql.NullString
		var maxLen sql.NullInt64
		var key string
		if err := rows.Scan(&c.Name, &c.Type, &c.IsNullable, &def, &maxLen, &key); err != nil {
			return nil, fmt.Errorf("scan column row: %w", err)
		}
		if def.Valid {
			c.Default = &def.String
		}
		if maxLen.Valid {
			v := maxLen.Int64
			c.MaxLength = &v
		}
		c.IsPrimaryKey = key == "PRI"
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("table '%s' not found in database '%s' or contains no columns", table, dbName)
	}
	return map[string]any{"alias": alias, "database": dbName, "table": table, "columns": cols}, nil
}

// handleReadQuery runs a checked query in a READ ONLY transaction and returns
// at most limit rows.
func handleReadQuery(conn *sql.DB, alias, dbName, q string, limit int) (map[string]any, error) {
	finalQuery, err := prepareReadQuery(q, limit)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, finalQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if err := checkDistinctColumns(cols); err != nil {
		return nil, err
	}
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}

	results := []map[string]any{}
	truncated := false
	for rows.Next() {
		if len(results) >= limit {
			truncated = true
			break
		}
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(cols))
		for i, col := range cols {
			row[col] = convertValue(values[i], colTypes[i].DatabaseTypeName())
		}
		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := map[string]any{"alias": alias, "database": dbName, "query": q, "row_count": len(results), "rows": results}
	if truncated {
		out["truncated"] = true
	}
	return out, nil
}

// checkDistinctColumns rejects results whose rows cannot be keyed by column
// name. The message gives positions only: a column name can quote the query.
func checkDistinctColumns(cols []string) error {
	seen := make(map[string]int, len(cols))
	for i, col := range cols {
		if first, ok := seen[col]; ok {
			return fmt.Errorf("result columns %d and %d have the same name; give each column a distinct alias", first+1, i+1)
		}
		seen[col] = i
	}
	return nil
}

// convertValue maps a driver value to a JSON-friendly one using the column's
// type name. go-sql-driver returns every text column as []byte, so guessing
// from content would turn VARCHAR "123" into a number.
func convertValue(v any, typeName string) any {
	switch x := v.(type) {
	case []byte:
		tn := strings.ToUpper(typeName)
		switch {
		case tn == "JSON":
			var j any
			if err := json.Unmarshal(x, &j); err == nil {
				return j
			}
			return string(x)
		case strings.Contains(tn, "BLOB") || strings.Contains(tn, "BINARY") || tn == "GEOMETRY" || tn == "BIT":
			return base64.StdEncoding.EncodeToString(x)
		default:
			return string(x)
		}
	case time.Time:
		return x.Format(time.RFC3339)
	default:
		return v
	}
}

// handleExecuteQuery runs a write statement. The caller has already checked
// that the alias and the route allow it.
func handleExecuteQuery(conn *sql.DB, alias, dbName, q string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	res, err := conn.ExecContext(ctx, q)
	if err != nil {
		return nil, err
	}
	rowsAffected, _ := res.RowsAffected()
	lastID, _ := res.LastInsertId()
	return map[string]any{
		"status":         "success",
		"alias":          alias,
		"database":       dbName,
		"rows_affected":  rowsAffected,
		"last_insert_id": lastID,
	}, nil
}
