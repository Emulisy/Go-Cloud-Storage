-- Offline rollback. Drain cleanup first. Preserve directories, hashes and pending work.
RENAME TABLE tbl_entry TO tbl_entry_before_rollback,
             tbl_app_password TO tbl_app_password_before_rollback,
             tbl_object_gc TO tbl_object_gc_before_rollback;
