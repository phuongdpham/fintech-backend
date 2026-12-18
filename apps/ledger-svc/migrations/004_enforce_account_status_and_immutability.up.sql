-- 004_enforce_account_status_and_immutability.up.sql
--
-- Enforce two DB-level financial invariants with zero extra client round-trips:
--   1. Active-account gate: journal_entries cannot be posted against FROZEN or
--      CLOSED accounts (SQLSTATE P0002 = frozen, P0003 = closed).
--   2. Append-only immutability: UPDATE and DELETE on journal_entries and
--      audit_log are rejected unconditionally (SQLSTATE P0004). Corrections
--      must be posted as reversing entries.

CREATE OR REPLACE FUNCTION enforce_active_account_on_journal_entry()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    acct_status VARCHAR(20);
BEGIN
    SELECT status INTO acct_status
    FROM accounts
    WHERE id = NEW.account_id AND tenant_id = NEW.tenant_id;

    IF acct_status = 'CLOSED' THEN
        RAISE EXCEPTION 'account % is closed', NEW.account_id
            USING ERRCODE = 'P0003';
    ELSIF acct_status = 'FROZEN' THEN
        RAISE EXCEPTION 'account % is frozen', NEW.account_id
            USING ERRCODE = 'P0002';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_journal_entries_active_account
    BEFORE INSERT ON journal_entries
    FOR EACH ROW
    EXECUTE FUNCTION enforce_active_account_on_journal_entry();

CREATE OR REPLACE FUNCTION forbid_ledger_mutation()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION '% is append-only; UPDATE and DELETE are forbidden', TG_TABLE_NAME
        USING ERRCODE = 'P0004';
END;
$$;

CREATE TRIGGER trg_journal_entries_immutable
    BEFORE UPDATE OR DELETE ON journal_entries
    FOR EACH ROW
    EXECUTE FUNCTION forbid_ledger_mutation();

CREATE TRIGGER trg_audit_log_immutable
    BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW
    EXECUTE FUNCTION forbid_ledger_mutation();
