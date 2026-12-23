-- The sales tax in total_cents. Each document keeps its own amount, so a later rate never changes it; documents from
-- before the tax have none.
ALTER TABLE billing_documents
    ADD COLUMN tax_cents BIGINT NOT NULL DEFAULT 0,
    ADD CONSTRAINT billing_documents_tax_check CHECK (tax_cents >= 0 AND tax_cents <= total_cents);
