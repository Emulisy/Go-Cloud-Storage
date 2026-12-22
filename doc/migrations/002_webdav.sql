-- Stop old writers first. Go backfills missing active files before serving HTTP.
CREATE TABLE IF NOT EXISTS tbl_entry (
    id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    user_id BIGINT UNSIGNED NOT NULL,
    parent_id BIGINT UNSIGNED NOT NULL DEFAULT 0,
    name VARBINARY(255) NOT NULL,
    user_file_id BIGINT UNSIGNED NULL,
    properties BLOB NULL,
    modified DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    UNIQUE KEY path_component (user_id, parent_id, name),
    UNIQUE KEY file_entry (user_file_id),
    FOREIGN KEY (user_id) REFERENCES tbl_user(id),
    FOREIGN KEY (user_file_id) REFERENCES tbl_user_file(id) ON DELETE CASCADE
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS tbl_app_password (
    id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    user_id BIGINT UNSIGNED NOT NULL,
    label VARCHAR(100) NOT NULL,
    secret_hash BINARY(32) NOT NULL,
    created DATETIME(6) DEFAULT CURRENT_TIMESTAMP(6),
    UNIQUE KEY credential (user_id, secret_hash),
    FOREIGN KEY (user_id) REFERENCES tbl_user(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- Durable cleanup outbox. Only uniquely allocated S3 addresses go here.
CREATE TABLE IF NOT EXISTS tbl_object_gc (
    addr VARBINARY(1024) PRIMARY KEY,
    file_sha CHAR(64) NOT NULL,
    due DATETIME NULL,
    KEY pending (due)
) ENGINE=InnoDB;
