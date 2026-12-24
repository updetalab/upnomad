package db

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

var (
	pgIdentRe     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	pgExtensionRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	nonIdentRe    = regexp.MustCompile(`[^a-z0-9_]+`)
)

// ValidateIdent enforces safe lowercase snake_case PostgreSQL identifiers.
func ValidateIdent(value, label string) (string, error) {
	val := strings.TrimSpace(value)
	if !pgIdentRe.MatchString(val) {
		suggested := strings.Trim(nonIdentRe.ReplaceAllString(strings.ToLower(val), "_"), "_")
		hint := ""
		if suggested != "" && pgIdentRe.MatchString(suggested) {
			hint = fmt.Sprintf(" (suggestion: %q)", suggested)
		}
		return "", fmt.Errorf("postgres %s must match [a-z][a-z0-9_]*: %q%s", label, value, hint)
	}
	switch val {
	case "postgres", "template0", "template1", "pgbouncer", PgBouncerAuthUser:
		return "", fmt.Errorf("%s %q is a reserved PostgreSQL system identifier", label, val)
	}
	return val, nil
}

// ParseExtensions validates and splits a comma-separated extension list.
func ParseExtensions(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		ext := strings.TrimSpace(part)
		if ext == "" {
			continue
		}
		if !pgExtensionRe.MatchString(ext) {
			return nil, fmt.Errorf("invalid PostgreSQL extension name: %q", ext)
		}
		out = append(out, ext)
	}
	return out, nil
}

// SQLLiteral escapes a string value for single-quoted PostgreSQL literals.
func SQLLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// RandomPassword generates a URL-safe random secret of approximately nBytes entropy.
func RandomPassword(nBytes int) (string, error) {
	if nBytes <= 0 {
		nBytes = 20
	}
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// BuildDSN formats a PostgreSQL connection URI with URL-escaped credentials (sslmode=disable).
func BuildDSN(user, password, host string, port int, dbName string) string {
	return BuildDSNWithTLS(user, password, host, port, dbName, false)
}

// BuildDSNWithTLS formats a PostgreSQL connection URI using sslmode=require when tlsEnabled is true.
func BuildDSNWithTLS(user, password, host string, port int, dbName string, tlsEnabled bool) string {
	sslMode := "disable"
	if tlsEnabled {
		sslMode = "require"
	}
	u := &url.URL{
		Scheme:   "postgresql",
		User:     url.UserPassword(user, password),
		Host:     net.JoinHostPort(host, fmt.Sprintf("%d", port)),
		Path:     "/" + dbName,
		RawQuery: "sslmode=" + sslMode,
	}
	return u.String()
}

// ReplaceDSNPort returns dsn with its port updated to newPort.
func ReplaceDSNPort(dsn string, newPort int) string {
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() == "" {
		return dsn
	}
	u.Host = net.JoinHostPort(u.Hostname(), fmt.Sprintf("%d", newPort))
	return u.String()
}

// BuildCreateDBSQL constructs idempotent role creation, database creation, schema grants, and extensions.
func BuildCreateDBSQL(dbName, user, password string, extensions []string, ifNotExists bool) (string, error) {
	db, err := ValidateIdent(dbName, "database name")
	if err != nil {
		return "", err
	}
	role, err := ValidateIdent(user, "user name")
	if err != nil {
		return "", err
	}
	pwLit := SQLLiteral(password)

	lines := []string{
		"DO $$",
		"BEGIN",
		fmt.Sprintf("  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = %s) THEN", SQLLiteral(role)),
		fmt.Sprintf("    CREATE ROLE %s WITH LOGIN PASSWORD %s;", role, pwLit),
		"  ELSE",
		fmt.Sprintf("    ALTER ROLE %s WITH LOGIN PASSWORD %s;", role, pwLit),
		"  END IF;",
		"END",
		"$$;",
	}
	if ifNotExists {
		lines = append(lines,
			fmt.Sprintf("SELECT 'CREATE DATABASE %s OWNER %s'", db, role),
			fmt.Sprintf("WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = %s)\\gexec", SQLLiteral(db)),
		)
	} else {
		lines = append(lines, fmt.Sprintf("CREATE DATABASE %s OWNER %s;", db, role))
	}

	lines = append(lines,
		fmt.Sprintf("GRANT ALL PRIVILEGES ON DATABASE %s TO %s;", db, role),
		fmt.Sprintf("\\c %s", db),
		fmt.Sprintf("ALTER SCHEMA public OWNER TO %s;", role),
		fmt.Sprintf("GRANT ALL ON SCHEMA public TO %s;", role),
		fmt.Sprintf("ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON TABLES TO %s;", role),
		fmt.Sprintf("ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON SEQUENCES TO %s;", role),
	)
	for _, ext := range extensions {
		if !pgExtensionRe.MatchString(ext) {
			return "", fmt.Errorf("invalid PostgreSQL extension name: %q", ext)
		}
		lines = append(lines, fmt.Sprintf(`CREATE EXTENSION IF NOT EXISTS "%s";`, ext))
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// BuildDropDBSQL constructs DROP DATABASE SQL with optional active connection termination and role drop.
func BuildDropDBSQL(dbName, user string, force, dropUser bool) (string, error) {
	db, err := ValidateIdent(dbName, "database name")
	if err != nil {
		return "", err
	}
	var lines []string
	if force {
		lines = append(lines, fmt.Sprintf(
			"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = %s AND pid <> pg_backend_pid();",
			SQLLiteral(db),
		))
	}
	lines = append(lines, fmt.Sprintf("DROP DATABASE IF EXISTS %s;", db))
	if dropUser {
		roleName := user
		if strings.TrimSpace(roleName) == "" {
			roleName = db
		}
		role, err := ValidateIdent(roleName, "user name")
		if err != nil {
			return "", err
		}
		lines = append(lines, fmt.Sprintf("DROP ROLE IF EXISTS %s;", role))
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// BuildRotatePasswordSQL updates a PostgreSQL role password safely.
func BuildRotatePasswordSQL(user, password string) (string, error) {
	role, err := ValidateIdent(user, "user name")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("ALTER ROLE %s WITH LOGIN PASSWORD %s;\n", role, SQLLiteral(password)), nil
}
