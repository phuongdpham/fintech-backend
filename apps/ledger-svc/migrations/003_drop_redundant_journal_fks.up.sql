-- 003_drop_redundant_journal_fks.up.sql
--
-- Drop the two single-column foreign keys on journal_entries that are
-- strictly implied by existing NOT NULL composite foreign keys:
--   * journal_entries_transaction_id_fkey (implied by fk_je_tx_tenant)
--   * journal_entries_account_id_fkey     (implied by fk_je_acct_tenant + fk_acct_curr)
--
-- Reduces FK trigger checks and FOR KEY SHARE lock acquisitions from
-- 10 down to 6 per two-leg transfer with zero loss of referential,
-- currency, or tenant-isolation guarantees.

ALTER TABLE journal_entries
    DROP CONSTRAINT IF EXISTS journal_entries_transaction_id_fkey,
    DROP CONSTRAINT IF EXISTS journal_entries_account_id_fkey;
