-- 001_initial_schema
CREATE TABLE IF NOT EXISTS audit.schema_migrations (version UInt32, name String, checksum String) ENGINE = Memory;
CREATE TABLE IF NOT EXISTS audit.audit_logs (id String) ENGINE = Memory;
CREATE TABLE IF NOT EXISTS audit.k8s_events (id String) ENGINE = Memory;
