-- Run after 002. One atomic ALTER, also safe after a fresh table.sql install.
SET @ddl = IF(
    EXISTS (SELECT 1 FROM information_schema.columns
            WHERE table_schema = DATABASE() AND table_name = 'tbl_app_password'
              AND column_name = 'scope_entry_id'),
    'SELECT 1 WHERE FALSE',
    'ALTER TABLE tbl_app_password ADD COLUMN scope_entry_id BIGINT UNSIGNED NULL,
     ADD CONSTRAINT fk_app_password_scope FOREIGN KEY (scope_entry_id) REFERENCES tbl_entry(id) ON DELETE CASCADE'
);
PREPARE migrate_scope FROM @ddl;
EXECUTE migrate_scope;
DEALLOCATE PREPARE migrate_scope;
