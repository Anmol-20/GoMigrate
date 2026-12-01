-- Durable queue for initial and recovery migration executions.
-- Jobs are inserted in the same metadata transaction as their execution.
-- Expired PROCESSING jobs require reconciliation; they are never auto-replayed.

CREATE TABLE migration_jobs (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    execution_id BIGINT NOT NULL,
    job_type ENUM('EXECUTE', 'RECOVER') NOT NULL,
    status ENUM(
        'PENDING',
        'PROCESSING',
        'COMPLETED',
        'FAILED',
        'RECONCILIATION_REQUIRED'
    ) NOT NULL DEFAULT 'PENDING',
    attempts INT UNSIGNED NOT NULL DEFAULT 0,
    available_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    started_at TIMESTAMP NULL,
    completed_at TIMESTAMP NULL,
    locked_by VARCHAR(128) NULL,
    locked_until TIMESTAMP NULL,
    last_error TEXT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,

    CONSTRAINT uq_migration_jobs_execution UNIQUE (execution_id),
    CONSTRAINT fk_migration_jobs_execution
        FOREIGN KEY (execution_id)
        REFERENCES migration_executions(id)
        ON DELETE RESTRICT,

    INDEX idx_migration_jobs_pending (status, available_at, id),
    INDEX idx_migration_jobs_lease (status, locked_until),
    CONSTRAINT chk_migration_jobs_attempts CHECK (attempts >= 0)
) ENGINE=InnoDB;
