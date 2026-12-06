package db

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// TargetHost represents a host definition from the database with associated groups.
type TargetHost struct {
	Host   string
	Name   string
	Groups []string
}

// DB holds separate SQLite pools for writes and concurrent reads.
type DB struct {
	write *sql.DB
	read  *sql.DB
}

//go:embed migrations/001_initial.sql
var initialSchema string

// New opens the SQLite pools and applies migrations before opening the read pool.
func New(ctx context.Context, path string) (*DB, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}

	fileURI := "file:" + (&url.URL{Path: path}).EscapedPath()
	writeParams := url.Values{
		"_pragma": {"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(NORMAL)", "foreign_keys(ON)"},
		"_txlock": {"immediate"},
	}
	write, err := sql.Open("sqlite", fileURI+"?"+writeParams.Encode())
	if err != nil {
		return nil, fmt.Errorf("open SQLite writer: %w", err)
	}
	write.SetMaxOpenConns(1)
	write.SetMaxIdleConns(1)

	if err := write.PingContext(ctx); err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("ping SQLite writer: %w", err)
	}
	if err := migrate(ctx, write); err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("migrate SQLite: %w", err)
	}

	read, err := sql.Open("sqlite", fileURI+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("open SQLite readers: %w", err)
	}
	read.SetMaxOpenConns(4)
	read.SetMaxIdleConns(4)

	if err := read.PingContext(ctx); err != nil {
		_ = read.Close()
		_ = write.Close()
		return nil, fmt.Errorf("ping SQLite reader: %w", err)
	}
	return &DB{write: write, read: read}, nil
}

// Close closes the read pool and then the write pool.
func (db *DB) Close() error {
	readErr := db.read.Close()
	return errors.Join(readErr, db.write.Close())
}

// Ping checks if the database can serve reads.
func (db *DB) Ping(ctx context.Context) error {
	return db.read.PingContext(ctx)
}

func migrate(ctx context.Context, write *sql.DB) error {
	tx, err := write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		var hasHosts, hasName bool
		err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) > 0, COUNT(*) FILTER (WHERE name = 'name') > 0
			FROM pragma_table_info('hosts')`).Scan(&hasHosts, &hasName)
		if err != nil {
			return fmt.Errorf("inspect existing hosts table: %w", err)
		}
		if hasHosts && !hasName {
			// Preserve targets from the legacy table that preceded friendly names.
			if _, err := tx.ExecContext(ctx, `
				ALTER TABLE hosts ADD COLUMN name TEXT NOT NULL DEFAULT '';
				UPDATE hosts SET name = host;`); err != nil {
				return fmt.Errorf("add names to legacy hosts: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, initialSchema); err != nil {
			return fmt.Errorf("apply initial schema: %w", err)
		}
	case 1:
	default:
		return fmt.Errorf("unsupported schema version %d", version)
	}
	return tx.Commit()
}

// SeedDefaultHosts populates the database with default hosts, friendly names, and groups if empty.
func (db *DB) SeedDefaultHosts(ctx context.Context, defaultHosts []string) error {
	hosts, err := db.GetHosts(ctx)
	if err != nil {
		return err
	}
	if len(hosts) > 0 {
		return nil // Already has targets
	}

	// Predefined names & default groups
	nameMap := map[string]string{
		"google.com":     "Google Search",
		"github.com":     "GitHub",
		"cloudflare.com": "Cloudflare CDN",
		"8.8.8.8":        "Google DNS",
	}

	groupsMap := map[string][]string{
		"google.com":     {"web", "public"},
		"github.com":     {"web", "infrastructure"},
		"cloudflare.com": {"web"},
		"8.8.8.8":        {"dns", "public"},
	}

	slog.Info("[DB] Database is empty. Seeding default targets with groups", "targets", defaultHosts)
	for _, h := range defaultHosts {
		name, ok := nameMap[h]
		if !ok {
			name = h
		}
		grps := groupsMap[h]
		if len(grps) == 0 {
			grps = []string{"default"}
		}
		if err := db.AddHost(ctx, h, name, grps); err != nil {
			slog.Warn("[DB] Failed to seed default target", "host", h, "error", err)
		}
	}
	return nil
}

// AddHost inserts/updates a host, registers new groups, and links them.
func (db *DB) AddHost(ctx context.Context, host, name string, groups []string) error {
	host = strings.TrimSpace(host)
	name = strings.TrimSpace(name)
	if host == "" {
		return fmt.Errorf("host address cannot be empty")
	}
	if name == "" {
		name = host
	}

	tx, err := db.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Insert or update host friendly name
	_, err = tx.ExecContext(ctx, "INSERT INTO hosts (host, name) VALUES (?, ?) ON CONFLICT(host) DO UPDATE SET name=?", host, name, name)
	if err != nil {
		return fmt.Errorf("failed to insert/update host row: %w", err)
	}

	var hostID int64
	err = tx.QueryRowContext(ctx, "SELECT id FROM hosts WHERE host = ?", host).Scan(&hostID)
	if err != nil {
		return fmt.Errorf("failed to retrieve host ID: %w", err)
	}

	// Remove existing group links for this host
	_, err = tx.ExecContext(ctx, "DELETE FROM host_groups WHERE host_id = ?", hostID)
	if err != nil {
		return fmt.Errorf("failed to clean old host groups: %w", err)
	}

	// Link new groups
	for _, gName := range groups {
		gName = strings.TrimSpace(gName)
		if gName == "" {
			continue
		}

		// Insert group if it does not exist
		_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO groups (name) VALUES (?)", gName)
		if err != nil {
			return fmt.Errorf("failed to insert group %q: %w", gName, err)
		}

		var groupID int64
		err = tx.QueryRowContext(ctx, "SELECT id FROM groups WHERE name = ?", gName).Scan(&groupID)
		if err != nil {
			return fmt.Errorf("failed to retrieve group ID: %w", err)
		}

		// Link host to group
		_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO host_groups (host_id, group_id) VALUES (?, ?)", hostID, groupID)
		if err != nil {
			return fmt.Errorf("failed to link host to group: %w", err)
		}
	}

	return tx.Commit()
}

// UpdateHost modifies a host's address, name, and updates its group links.
func (db *DB) UpdateHost(ctx context.Context, oldHost, newHost, name string, groups []string) error {
	oldHost = strings.TrimSpace(oldHost)
	newHost = strings.TrimSpace(newHost)
	name = strings.TrimSpace(name)
	if oldHost == "" || newHost == "" {
		return fmt.Errorf("host address cannot be empty")
	}
	if name == "" {
		name = newHost
	}

	tx, err := db.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Update host address and name
	_, err = tx.ExecContext(ctx, "UPDATE hosts SET host = ?, name = ? WHERE host = ?", newHost, name, oldHost)
	if err != nil {
		return fmt.Errorf("failed to update host row: %w", err)
	}

	var hostID int64
	err = tx.QueryRowContext(ctx, "SELECT id FROM hosts WHERE host = ?", newHost).Scan(&hostID)
	if err != nil {
		return fmt.Errorf("failed to retrieve host ID: %w", err)
	}

	// Remove existing group links for this host
	_, err = tx.ExecContext(ctx, "DELETE FROM host_groups WHERE host_id = ?", hostID)
	if err != nil {
		return fmt.Errorf("failed to clean old host groups: %w", err)
	}

	// Link new groups
	for _, gName := range groups {
		gName = strings.TrimSpace(gName)
		if gName == "" {
			continue
		}

		// Insert group if it does not exist
		_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO groups (name) VALUES (?)", gName)
		if err != nil {
			return fmt.Errorf("failed to insert group %q: %w", gName, err)
		}

		var groupID int64
		err = tx.QueryRowContext(ctx, "SELECT id FROM groups WHERE name = ?", gName).Scan(&groupID)
		if err != nil {
			return fmt.Errorf("failed to retrieve group ID: %w", err)
		}

		// Link host to group
		_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO host_groups (host_id, group_id) VALUES (?, ?)", hostID, groupID)
		if err != nil {
			return fmt.Errorf("failed to link host to group: %w", err)
		}
	}

	return tx.Commit()
}

// DeleteHost deletes a host from the database (foreign keys handle host_groups cleanup).
func (db *DB) DeleteHost(ctx context.Context, host string) error {
	_, err := db.write.ExecContext(ctx, "DELETE FROM hosts WHERE host = ?", host)
	if err != nil {
		return fmt.Errorf("failed to delete host: %w", err)
	}
	return nil
}

// GetHosts returns all monitored hosts sorted alphabetically.
func (db *DB) GetHosts(ctx context.Context) ([]TargetHost, error) {
	return db.GetHostsFiltered(ctx, "")
}

// GetHostsFiltered returns monitored hosts, optionally filtered by a group name.
func (db *DB) GetHostsFiltered(ctx context.Context, groupFilter string) ([]TargetHost, error) {
	var rows *sql.Rows
	var err error

	groupFilter = strings.TrimSpace(groupFilter)

	if groupFilter != "" {
		query := `
		SELECT h.host, h.name, GROUP_CONCAT(g2.name, ',') AS groups
		FROM hosts h
		JOIN host_groups hg ON h.id = hg.host_id
		JOIN groups g ON hg.group_id = g.id
		LEFT JOIN host_groups hg2 ON h.id = hg2.host_id
		LEFT JOIN groups g2 ON hg2.group_id = g2.id
		WHERE g.name = ?
		GROUP BY h.id
		ORDER BY h.host ASC;`
		rows, err = db.read.QueryContext(ctx, query, groupFilter)
	} else {
		query := `
		SELECT h.host, h.name, GROUP_CONCAT(g.name, ',') AS groups
		FROM hosts h
		LEFT JOIN host_groups hg ON h.id = hg.host_id
		LEFT JOIN groups g ON hg.group_id = g.id
		GROUP BY h.id
		ORDER BY h.host ASC;`
		rows, err = db.read.QueryContext(ctx, query)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to query filtered hosts: %w", err)
	}
	defer rows.Close()

	var hosts []TargetHost
	for rows.Next() {
		var h TargetHost
		var groupConcat sql.NullString
		if err := rows.Scan(&h.Host, &h.Name, &groupConcat); err != nil {
			return nil, fmt.Errorf("failed to scan host row: %w", err)
		}

		if groupConcat.Valid {
			for _, grp := range strings.Split(groupConcat.String, ",") {
				grp = strings.TrimSpace(grp)
				if grp != "" {
					h.Groups = append(h.Groups, grp)
				}
			}
		}
		hosts = append(hosts, h)
	}

	return hosts, rows.Err()
}

// GetGroups returns all unique group names sorted alphabetically.
func (db *DB) GetGroups(ctx context.Context) ([]string, error) {
	rows, err := db.read.QueryContext(ctx, "SELECT name FROM groups ORDER BY name ASC")
	if err != nil {
		return nil, fmt.Errorf("failed to query groups: %w", err)
	}
	defer rows.Close()

	var groups []string
	for rows.Next() {
		var gName string
		if err := rows.Scan(&gName); err != nil {
			return nil, fmt.Errorf("failed to scan group row: %w", err)
		}
		groups = append(groups, gName)
	}
	return groups, rows.Err()
}

// GroupInfo holds group statistics for UI management.
type GroupInfo struct {
	Name      string
	HostCount int
}

// CreateGroup inserts a new group into the database.
func (db *DB) CreateGroup(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("group name cannot be empty")
	}
	_, err := db.write.ExecContext(ctx, "INSERT OR IGNORE INTO groups (name) VALUES (?)", name)
	if err != nil {
		return fmt.Errorf("failed to create group: %w", err)
	}
	return nil
}

// DeleteGroup deletes a group from the database.
func (db *DB) DeleteGroup(ctx context.Context, name string) error {
	_, err := db.write.ExecContext(ctx, "DELETE FROM groups WHERE name = ?", name)
	if err != nil {
		return fmt.Errorf("failed to delete group: %w", err)
	}
	return nil
}

// GetGroupsInfo returns all groups and the count of hosts associated with each.
func (db *DB) GetGroupsInfo(ctx context.Context) ([]GroupInfo, error) {
	query := `
	SELECT g.name, COUNT(hg.host_id) AS host_count
	FROM groups g
	LEFT JOIN host_groups hg ON g.id = hg.group_id
	GROUP BY g.id
	ORDER BY g.name ASC;`
	rows, err := db.read.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query group info: %w", err)
	}
	defer rows.Close()

	var list []GroupInfo
	for rows.Next() {
		var gi GroupInfo
		if err := rows.Scan(&gi.Name, &gi.HostCount); err != nil {
			return nil, fmt.Errorf("failed to scan group info: %w", err)
		}
		list = append(list, gi)
	}
	return list, rows.Err()
}
