package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/Anmol-20/gomigrate/internal/config"
	"github.com/Anmol-20/gomigrate/internal/database"
	"github.com/Anmol-20/gomigrate/internal/jobqueue"
	"github.com/Anmol-20/gomigrate/internal/repository"
	"github.com/Anmol-20/gomigrate/internal/security"
	"github.com/Anmol-20/gomigrate/internal/service"
	"github.com/Anmol-20/gomigrate/internal/worker"
)

func main() {
	if err := godotenv.Load(); err != nil {
		log.Println("No .env file found; using system environment")
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	db, err := database.NewMySQL(cfg)
	if err != nil {
		log.Fatalf("metadata database initialization failed: %v", err)
	}
	defer db.Close()

	encryptor, err := security.NewEncryptor(cfg.EncryptionKey)
	if err != nil {
		log.Fatalf("encryption initialization failed: %v", err)
	}

	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "gomigrate-worker"
	}
	workerID := env("GOMIGRATE_WORKER_ID", fmt.Sprintf("%s-%d", hostname, os.Getpid()))

	workerConfig := worker.DefaultConfig(workerID)
	workerConfig.PollInterval, err = durationEnv("GOMIGRATE_WORKER_POLL_INTERVAL", workerConfig.PollInterval)
	if err != nil {
		log.Fatalf("worker poll interval: %v", err)
	}
	workerConfig.LeaseDuration, err = durationEnv("GOMIGRATE_WORKER_LEASE_DURATION", workerConfig.LeaseDuration)
	if err != nil {
		log.Fatalf("worker lease duration: %v", err)
	}
	workerConfig.HeartbeatInterval, err = durationEnv("GOMIGRATE_WORKER_HEARTBEAT_INTERVAL", workerConfig.HeartbeatInterval)
	if err != nil {
		log.Fatalf("worker heartbeat interval: %v", err)
	}
	workerConfig.ShutdownTimeout, err = durationEnv("GOMIGRATE_WORKER_SHUTDOWN_TIMEOUT", workerConfig.ShutdownTimeout)
	if err != nil {
		log.Fatalf("worker shutdown timeout: %v", err)
	}
	workerConfig.MaxConcurrentJobs, err = intEnv("GOMIGRATE_WORKER_MAX_CONCURRENT", workerConfig.MaxConcurrentJobs)
	if err != nil {
		log.Fatalf("worker max concurrency: %v", err)
	}

	connectionRepo := repository.NewMySQLConnectionRepository(db)
	connectionService := service.NewConnectionService(connectionRepo, encryptor)
	planRepo := repository.NewMySQLMigrationPlanRepository(db)
	executionRepo := repository.NewMySQLMigrationExecutionRepository(db)
	executionService := service.NewMigrationExecutionService(
		planRepo, executionRepo, connectionService,
	)
	queueRepo := jobqueue.NewMySQLRepository(db)

	jobWorker, err := worker.New(queueRepo, executionService, workerConfig, log.Default())
	if err != nil {
		log.Fatalf("worker configuration error: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf(
		"GoMigrate worker %q started (poll=%s lease=%s heartbeat=%s concurrency=%d)",
		workerConfig.WorkerID,
		workerConfig.PollInterval,
		workerConfig.LeaseDuration,
		workerConfig.HeartbeatInterval,
		workerConfig.MaxConcurrentJobs,
	)
	if err := jobWorker.Run(ctx); err != nil {
		log.Fatalf("worker stopped with error: %v", err)
	}
	log.Printf("GoMigrate worker %q stopped", workerConfig.WorkerID)
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func durationEnv(key string, fallback time.Duration) (time.Duration, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a Go duration: %w", key, err)
	}
	return parsed, nil
}

func intEnv(key string, fallback int) (int, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	return parsed, nil
}
