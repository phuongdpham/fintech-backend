-- 003_drop_redundant_journal_fks.down.sql

ALTER TABLE journal_entries
    ADD CONSTRAINT journal_entries_transaction_id_fkey
        FOREIGN KEY (transaction_id) REFERENCES transactions (id),
    ADD CONSTRAINT journal_entries_account_id_fkey
        FOREIGN KEY (account_id) REFERENCES accounts (id);
