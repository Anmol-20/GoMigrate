-- Add execution type and recovery lineage.
-- Existing executions are backfilled as INITIAL.

ALTER TABLE migration_executions
    ADD COLUMN execution_kind VARCHAR(16)
        NOT NULL DEFAULT 'INITIAL'
        AFTER plan_id,

    ADD COLUMN recovery_of_execution_id BIGINT NULL
        AFTER execution_kind,

    ADD CONSTRAINT chk_migration_execution_kind
        CHECK (
            (
                execution_kind = 'INITIAL'
                AND recovery_of_execution_id IS NULL
            )
            OR
            (
                execution_kind = 'RECOVERY'
                AND recovery_of_execution_id IS NOT NULL
                AND recovery_of_execution_id <> id
            )
        ),

    ADD UNIQUE KEY uq_migration_execution_id_plan (id, plan_id),

    ADD KEY idx_migration_execution_recovery_plan
        (recovery_of_execution_id, plan_id),

    ADD CONSTRAINT fk_migration_execution_recovery
        FOREIGN KEY (recovery_of_execution_id, plan_id)
        REFERENCES migration_executions (id, plan_id)
        ON UPDATE RESTRICT
        ON DELETE RESTRICT;