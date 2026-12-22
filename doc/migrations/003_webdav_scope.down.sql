-- Offline only. Older builds would grant full access to scoped credentials.
DELETE FROM tbl_app_password WHERE scope_entry_id IS NOT NULL;
ALTER TABLE tbl_app_password DROP FOREIGN KEY fk_app_password_scope, DROP COLUMN scope_entry_id;
