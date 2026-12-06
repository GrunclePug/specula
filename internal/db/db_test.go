package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestDBOperations(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t, filepath.Join(t.TempDir(), "nested ?#%", "specula.db"))

	// 2. Add Target with groups
	if err := database.AddHost(ctx, "first.example", "Example DNS", []string{"dns", "public"}); err != nil {
		t.Fatalf("Failed to add target: %v", err)
	}

	// 3. Add Duplicate (should update friendly name and reset groups list)
	if err := database.AddHost(ctx, "first.example", "Example DNS Alternate", []string{"public"}); err != nil {
		t.Fatalf("Failed to add duplicate target: %v", err)
	}

	// 4. Retrieve targets
	hosts, err := database.GetHosts(ctx)
	if err != nil {
		t.Fatalf("Failed to query targets: %v", err)
	}
	if len(hosts) != 1 || hosts[0].Host != "first.example" || hosts[0].Name != "Example DNS Alternate" {
		t.Fatalf("Unexpected targets list: %v", hosts)
	}
	if len(hosts[0].Groups) != 1 || hosts[0].Groups[0] != "public" {
		t.Errorf("Unexpected target groups: %v", hosts[0].Groups)
	}

	// 5. Filter by group
	filtered, err := database.GetHostsFiltered(ctx, "public")
	if err != nil {
		t.Fatalf("Failed to query filtered targets: %v", err)
	}
	if len(filtered) != 1 {
		t.Errorf("Expected 1 filtered target, got: %d", len(filtered))
	}

	emptyFiltered, err := database.GetHostsFiltered(ctx, "nonexistent")
	if err != nil {
		t.Fatalf("Failed to query nonexistent group: %v", err)
	}
	if len(emptyFiltered) != 0 {
		t.Errorf("Expected 0 filtered targets, got: %d", len(emptyFiltered))
	}

	// 5b. Update Target (change address from 8.8.8.8 to 8.8.4.4, change name, change groups)
	if err := database.UpdateHost(ctx, "first.example", "second.example", "Example DNS Alternate Two", []string{"dns", "public"}); err != nil {
		t.Fatalf("Failed to update target: %v", err)
	}

	// Verify update changes
	hosts, err = database.GetHosts(ctx)
	if err != nil {
		t.Fatalf("Failed to query targets after update: %v", err)
	}
	if len(hosts) != 1 || hosts[0].Host != "second.example" || hosts[0].Name != "Example DNS Alternate Two" {
		t.Fatalf("Unexpected updated target list: %v", hosts)
	}
	if len(hosts[0].Groups) != 2 || hosts[0].Groups[0] != "dns" || hosts[0].Groups[1] != "public" {
		t.Errorf("Unexpected updated groups list: %v", hosts[0].Groups)
	}

	// 6. Delete Target
	if err := database.DeleteHost(ctx, "second.example"); err != nil {
		t.Fatalf("Failed to delete target: %v", err)
	}

	// 7. Verify deletion
	hosts, err = database.GetHosts(ctx)
	if err != nil {
		t.Fatalf("Failed to query targets after delete: %v", err)
	}
	if len(hosts) != 0 {
		t.Errorf("Expected empty targets list, got: %v", hosts)
	}

}

func openTestDB(t *testing.T, path string) *DB {
	t.Helper()
	database, err := New(t.Context(), path)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close test database: %v", err)
		}
	})
	return database
}

func TestForeignKeyCascades(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t, filepath.Join(t.TempDir(), "specula.db"))
	// Force a new physical writer for each operation to exercise the DSN.
	database.write.SetMaxIdleConns(0)

	if err := database.AddHost(ctx, "first.example", "First", []string{"public", "web"}); err != nil {
		t.Fatal(err)
	}
	if err := database.AddHost(ctx, "second.example", "Second", []string{"public"}); err != nil {
		t.Fatal(err)
	}

	checkLinks := func(want int) {
		t.Helper()
		var got int
		if err := database.read.QueryRowContext(ctx, "SELECT COUNT(*) FROM host_groups").Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("host_groups contains %d links, want %d", got, want)
		}
	}
	checkLinks(3)
	if err := database.DeleteHost(ctx, "second.example"); err != nil {
		t.Fatal(err)
	}
	checkLinks(2)
	if err := database.DeleteGroup(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	checkLinks(1)
}

func TestReadPoolSnapshotsDuringWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	database := openTestDB(t, filepath.Join(t.TempDir(), "specula.db"))
	if got := database.write.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("writer pool limit = %d, want 1", got)
	}
	if got := database.read.Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("reader pool limit = %d, want 4", got)
	}

	checkSnapshot := func(tx *sql.Tx) {
		t.Helper()
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM hosts").Scan(&count); err != nil || count != 0 {
			t.Fatalf("snapshot host count = %d, error = %v, want 0", count, err)
		}
	}
	var readers []*sql.Tx
	for range 4 {
		tx, err := database.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		checkSnapshot(tx)
		readers = append(readers, tx)
	}

	// All reader connections hold snapshots while a writer commits.
	if err := database.AddHost(ctx, "new.example", "New", nil); err != nil {
		t.Fatalf("write with active readers: %v", err)
	}
	for _, tx := range readers {
		checkSnapshot(tx)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := database.read.ExecContext(ctx, "DELETE FROM hosts"); err == nil {
		t.Fatal("read pool accepted a write")
	}

	// The normal read path can run while a writer holds the writer connection.
	writer, err := database.write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	hosts, err := database.GetHosts(ctx)
	if err != nil || len(hosts) != 1 || hosts[0].Host != "new.example" {
		t.Fatalf("read with an active writer = %v, error = %v", hosts, err)
	}
}

func TestMigrateExistingDatabase(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "specula.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	_, err = old.ExecContext(ctx, initialSchema+`
		PRAGMA user_version = 0;
		INSERT INTO hosts (id, host, name) VALUES (1, 'monitor.example', 'Monitor');
		INSERT INTO groups (id, name) VALUES (1, 'public');
		INSERT INTO host_groups (host_id, group_id) VALUES (1, 1), (2, 1), (1, 2);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	database := openTestDB(t, path)
	groups, err := database.GetGroupsInfo(ctx)
	if err != nil || len(groups) != 1 || groups[0] != (GroupInfo{Name: "public", HostCount: 1}) {
		t.Fatalf("migrated groups = %v, error = %v", groups, err)
	}
	var links, version int
	err = database.read.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM host_groups), user_version FROM pragma_user_version").Scan(&links, &version)
	if err != nil || links != 1 || version != 1 {
		t.Fatalf("after migration links = %d, version = %d, error = %v", links, version, err)
	}
}

func TestMigrateLegacyHosts(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "specula.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	_, err = old.ExecContext(ctx, `
		CREATE TABLE hosts (id INTEGER PRIMARY KEY, host TEXT UNIQUE NOT NULL);
		INSERT INTO hosts (host) VALUES ('legacy.example');`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	database := openTestDB(t, path)
	hosts, err := database.GetHosts(ctx)
	if err != nil || len(hosts) != 1 || hosts[0].Host != "legacy.example" || hosts[0].Name != "legacy.example" {
		t.Fatalf("migrated legacy hosts = %v, error = %v", hosts, err)
	}
}
