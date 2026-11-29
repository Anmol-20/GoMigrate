
-- One-time execution claim for each migration plan.
-- A claim is created in the same transaction as its initial execution.

CREATE TABLE migration_plan_execution_claims (
    plan_id BIGINT NOT NULL,
    execution_id BIGINT NULL,
    claimed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,

    PRIMARY KEY (plan_id),
    UNIQUE KEY uq_execution_claim_execution_id (execution_id),

    CONSTRAINT fk_execution_claim_plan
        FOREIGN KEY (plan_id)
        REFERENCES migration_plans(id),

    CONSTRAINT fk_execution_claim_execution
        FOREIGN KEY (execution_id)
        REFERENCES migration_executions(id)
) ENGINE=InnoDB;

-- Preserve existing execution history.
-- The earliest execution becomes the original claim for each plan.
INSERT INTO migration_plan_execution_claims (
    plan_id,
    execution_id
)
SELECT
    plan_id,
    MIN(id)
FROM migration_executions
GROUP BY plan_id;
