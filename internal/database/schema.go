package database

import (
	"database/sql"
	"fmt"
	"strings"
)

// SchemaManager manages database schema creation and migration
type SchemaManager struct {
	db *sql.DB
}

// NewSchemaManager creates a new schema manager
func NewSchemaManager(db *sql.DB) *SchemaManager {
	return &SchemaManager{db: db}
}

// EnsureTable ensures the ticker_data table exists with proper schema.
// The legacy profiles_blob column is intentionally not created: ladders now
// live in the sibling .profiles.db file. Old databases that still carry the
// column are read through the fallback in DataLoader.LoadProfile.
func (sm *SchemaManager) EnsureTable(scalarFields []string) error {
	// Create base table if it doesn't exist
	_, err := sm.db.Exec(`
		CREATE TABLE IF NOT EXISTS ticker_data (
			timestamp REAL PRIMARY KEY
		) WITHOUT ROWID
	`)
	if err != nil {
		return fmt.Errorf("failed to create base table: %w", err)
	}

	// Get existing columns
	existingColumns, err := tableColumns(sm.db)
	if err != nil {
		return fmt.Errorf("failed to get existing columns: %w", err)
	}

	// Add missing columns
	for _, field := range scalarFields {
		sanitized := sanitizeFieldName(field)
		if sanitized == "" || sanitized == "timestamp" || sanitized == "profiles_blob" {
			continue // Skip base columns and unusable names
		}

		if !existingColumns[sanitized] {
			// Determine column type (default to REAL for numbers)
			colType := "REAL"
			// Could check field name patterns here for TEXT fields if needed

			_, err := sm.db.Exec(fmt.Sprintf(
				"ALTER TABLE ticker_data ADD COLUMN %s %s",
				sanitized, colType,
			))
			if err != nil {
				// Column might already exist (race condition) - ignore
				if !strings.Contains(err.Error(), "duplicate column") {
					return fmt.Errorf("failed to add column %s: %w", sanitized, err)
				}
			}
		}
	}

	// timestamp is the primary key. The extra indexes only made each insert
	// update the same column twice.
	if err := DropRedundantTimestampIndexes(sm.db); err != nil {
		return err
	}

	return nil
}

// DropRedundantTimestampIndexes removes the timestamp indexes that duplicate
// the primary key. Safe to call on databases created before those indexes
// were dropped.
func DropRedundantTimestampIndexes(db *sql.DB) error {
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_timestamp_desc`); err != nil {
		return fmt.Errorf("failed to drop descending timestamp index: %w", err)
	}
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_timestamp_asc`); err != nil {
		return fmt.Errorf("failed to drop ascending timestamp index: %w", err)
	}
	return nil
}

// tableColumns returns the column names on ticker_data.
func tableColumns(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('ticker_data')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		columns[name] = true
	}

	return columns, rows.Err()
}

// sanitizeFieldName sanitizes a field name for use as a SQL column name
// Matches Python version's sanitize_field_name() behavior for compatibility
func sanitizeFieldName(field string) string {
	// Replace special characters with underscores (matches Python: replace('-', '_').replace('.', '_').replace(' ', '_'))
	result := strings.Builder{}
	for _, r := range field {
		if r == '-' || r == '.' || r == ' ' {
			result.WriteRune('_')
		} else if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			result.WriteRune(r)
		} else {
			result.WriteRune('_')
		}
	}

	sanitized := result.String()

	// Remove leading/trailing underscores (matches Python: strip('_'))
	sanitized = strings.Trim(sanitized, "_")

	// Ensure it starts with a letter or underscore (matches Python behavior)
	if len(sanitized) > 0 {
		first := sanitized[0]
		if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || first == '_') {
			sanitized = "_" + sanitized
		}
	}

	// A vendor key that sanitizes to a SQL keyword would be interpolated
	// unquoted into DDL/DML and break every write. Prefix it so every read and
	// write path derives the same safe column name.
	if sqliteReserved[strings.ToUpper(sanitized)] {
		sanitized = "_" + sanitized
	}

	return sanitized
}

// sqliteReserved lists words that cannot be used as an unquoted identifier.
// The column builders interpolate sanitized names, so they must not collide.
var sqliteReserved = map[string]bool{
	"ABORT": true, "ACTION": true, "ADD": true, "AFTER": true, "ALL": true,
	"ALTER": true, "ANALYZE": true, "AND": true, "AS": true, "ASC": true,
	"ATTACH": true, "AUTOINCREMENT": true, "BEFORE": true, "BEGIN": true,
	"BETWEEN": true, "BY": true, "CASCADE": true, "CASE": true, "CAST": true,
	"CHECK": true, "COLLATE": true, "COLUMN": true, "COMMIT": true,
	"CONFLICT": true, "CONSTRAINT": true, "CREATE": true, "CROSS": true,
	"CURRENT_DATE": true, "CURRENT_TIME": true, "CURRENT_TIMESTAMP": true,
	"DATABASE": true, "DEFAULT": true, "DEFERRABLE": true, "DEFERRED": true,
	"DELETE": true, "DESC": true, "DETACH": true, "DISTINCT": true, "DROP": true,
	"EACH": true, "ELSE": true, "END": true, "ESCAPE": true, "EXCEPT": true,
	"EXCLUSIVE": true, "EXISTS": true, "EXPLAIN": true, "FAIL": true, "FOR": true,
	"FOREIGN": true, "FROM": true, "FULL": true, "GLOB": true, "GROUP": true,
	"HAVING": true, "IF": true, "IGNORE": true, "IMMEDIATE": true, "IN": true,
	"INDEX": true, "INDEXED": true, "INITIALLY": true, "INNER": true,
	"INSERT": true, "INSTEAD": true, "INTERSECT": true, "INTO": true, "IS": true,
	"ISNULL": true, "JOIN": true, "KEY": true, "LEFT": true, "LIKE": true,
	"LIMIT": true, "MATCH": true, "NATURAL": true, "NO": true, "NOT": true,
	"NOTNULL": true, "NULL": true, "OF": true, "OFFSET": true, "ON": true,
	"OR": true, "ORDER": true, "OUTER": true, "PLAN": true, "PRAGMA": true,
	"PRIMARY": true, "QUERY": true, "RAISE": true, "RECURSIVE": true,
	"REFERENCES": true, "REGEXP": true, "REINDEX": true, "RELEASE": true,
	"RENAME": true, "REPLACE": true, "RESTRICT": true, "RIGHT": true,
	"ROLLBACK": true, "ROW": true, "ROWS": true, "SAVEPOINT": true,
	"SELECT": true, "SET": true, "TABLE": true, "TEMP": true, "TEMPORARY": true,
	"THEN": true, "TO": true, "TRANSACTION": true, "TRIGGER": true, "UNION": true,
	"UNIQUE": true, "UPDATE": true, "USING": true, "VACUUM": true,
	"VALUES": true, "VIEW": true, "VIRTUAL": true, "WHEN": true, "WHERE": true,
	"WITH": true, "WITHOUT": true,
}
