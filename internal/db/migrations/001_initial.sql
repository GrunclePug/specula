CREATE TABLE IF NOT EXISTS hosts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    host TEXT UNIQUE NOT NULL,
    name TEXT NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS groups (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT UNIQUE NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS host_groups (
    host_id INTEGER,
    group_id INTEGER,
    PRIMARY KEY (host_id, group_id),
    FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE,
    FOREIGN KEY (group_id) REFERENCES groups(id) ON DELETE CASCADE
);

-- Older versions could leave links behind when foreign keys were disabled.
DELETE FROM host_groups
WHERE NOT EXISTS (SELECT 1 FROM hosts WHERE hosts.id = host_groups.host_id)
   OR NOT EXISTS (SELECT 1 FROM groups WHERE groups.id = host_groups.group_id);

PRAGMA user_version = 1;
