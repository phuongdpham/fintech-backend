-- 004_enforce_account_status_and_immutability.down.sql

DROP TRIGGER IF EXISTS trg_audit_log_immutable ON audit_log;
DROP TRIGGER IF EXISTS trg_journal_entries_immutable ON journal_entries;
DROP TRIGGER IF EXISTS trg_journal_entries_active_account ON journal_entries;
DROP FUNCTION IF EXISTS forbid_ledger_mutation();
DROP FUNCTION IF EXISTS enforce_active_account_on_journal_entry();
