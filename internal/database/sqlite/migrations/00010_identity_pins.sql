-- +goose Up
-- github_id pins a binding to the numeric GitHub id, so whoever takes
-- over a released repository or organization name does not inherit it.
-- NULL means not seen yet.
ALTER TABLE repos ADD COLUMN github_id INTEGER;
ALTER TABLE projects ADD COLUMN org_github_id INTEGER;

-- An OIDC subject is only unique within its issuer. SQLite cannot drop
-- a column constraint, so the table is rebuilt.
CREATE TABLE users_new (
    id              TEXT PRIMARY KEY,
    email           TEXT NOT NULL UNIQUE,
    password_hash   TEXT,
    oidc_issuer     TEXT,
    oidc_subject    TEXT,
    role            TEXT NOT NULL DEFAULT 'admin',
    super_user      INTEGER NOT NULL DEFAULT 0,
    disabled        INTEGER NOT NULL DEFAULT 0,
    refresh_version INTEGER NOT NULL DEFAULT 0,
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_login_at   DATETIME
);
INSERT INTO users_new (id, email, password_hash, oidc_subject, role, super_user, disabled, refresh_version, created_at, last_login_at)
SELECT id, email, password_hash, oidc_subject, role, super_user, disabled, refresh_version, created_at, last_login_at FROM users;
DROP TABLE users;
ALTER TABLE users_new RENAME TO users;
CREATE UNIQUE INDEX idx_users_oidc ON users(oidc_issuer, oidc_subject);

-- +goose Down
DROP INDEX idx_users_oidc;
CREATE TABLE users_old (
    id              TEXT PRIMARY KEY,
    email           TEXT NOT NULL UNIQUE,
    password_hash   TEXT,
    oidc_subject    TEXT UNIQUE,
    role            TEXT NOT NULL DEFAULT 'admin',
    super_user      INTEGER NOT NULL DEFAULT 0,
    disabled        INTEGER NOT NULL DEFAULT 0,
    refresh_version INTEGER NOT NULL DEFAULT 0,
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_login_at   DATETIME
);
INSERT INTO users_old (id, email, password_hash, oidc_subject, role, super_user, disabled, refresh_version, created_at, last_login_at)
SELECT id, email, password_hash, oidc_subject, role, super_user, disabled, refresh_version, created_at, last_login_at FROM users;
DROP TABLE users;
ALTER TABLE users_old RENAME TO users;
ALTER TABLE projects DROP COLUMN org_github_id;
ALTER TABLE repos DROP COLUMN github_id;
