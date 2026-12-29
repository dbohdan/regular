package main

import (
	"bufio"
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

type appDB struct {
	db *sql.DB
}

func openAppDB(stateRoot string) (*appDB, error) {
	if err := os.MkdirAll(stateRoot, dirPerms); err != nil {
		return nil, fmt.Errorf("failed to create state directory: %v", err)
	}

	dbPath := filepath.Join(stateRoot, appDBFileName)
	// Enable WAL for concurrent readers (e.g. `regular status`) alongside a
	// writer, set a busy timeout so concurrent writers wait instead of
	// failing immediately, and use immediate transactions to avoid upgrade
	// deadlocks between readers and writers.
	dsn := dbPath +
		"?_pragma=busy_timeout(5000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(ON)" +
		"&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %v", err)
	}
	// SQLite allows one writer at a time. Serializing connections in process
	// plus busy_timeout in the DSN ensures concurrent job completions wait
	// rather than returning SQLITE_BUSY.
	db.SetMaxOpenConns(1)

	if err := createSchema(db); err != nil {
		db.Close()
		return nil, err
	}

	return &appDB{db: db}, nil
}

func (c *appDB) close() error {
	return c.db.Close()
}

func createSchema(db *sql.DB) error {
	_, err := db.Exec(`
	    PRAGMA foreign_keys=ON;

		CREATE TABLE IF NOT EXISTS completed_jobs (
			id INTEGER PRIMARY KEY,
			job_name TEXT NOT NULL,
			error TEXT,
			exit_status INTEGER NOT NULL,
			started DATETIME NOT NULL,
			finished DATETIME NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE INDEX IF NOT EXISTS idx_completed_jobs_job_name ON completed_jobs(job_name);

		CREATE TABLE IF NOT EXISTS job_logs (
			id INTEGER PRIMARY KEY,
			completed_job_id INTEGER NOT NULL,
			log_name TEXT NOT NULL,
			line_number INTEGER NOT NULL,
			line TEXT NOT NULL,
			FOREIGN KEY(completed_job_id) REFERENCES completed_jobs(id)
		);

		CREATE INDEX IF NOT EXISTS idx_job_logs_completed_job_id ON job_logs(completed_job_id);

		CREATE TABLE IF NOT EXISTS running_jobs (
			id INTEGER PRIMARY KEY,
			job_name TEXT NOT NULL,
			queue_name TEXT NOT NULL,
			started DATETIME NOT NULL
		);

		CREATE INDEX IF NOT EXISTS idx_running_jobs_job_name ON running_jobs(job_name);
	`)

	return err
}

type RunningJob struct {
	ID        int64
	JobName   string
	QueueName string
	Started   time.Time
}

func (c *appDB) saveCompletedJob(jobName string, completed CompletedJob, logs []logFile) error {
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if err := c.insertCompletedJob(tx, jobName, completed, logs); err != nil {
		return err
	}

	return tx.Commit()
}

func (c *appDB) insertCompletedJob(tx *sql.Tx, jobName string, completed CompletedJob, logs []logFile) error {
	result, err := tx.Exec(`
		INSERT INTO completed_jobs (
			job_name,
			error,
			exit_status,
			started,
			finished
		) VALUES (?, ?, ?, ?, ?)`,
		jobName,
		completed.Error,
		completed.ExitStatus,
		completed.Started,
		completed.Finished,
	)
	if err != nil {
		return err
	}

	jobID, err := result.LastInsertId()
	if err != nil {
		return err
	}

	for _, logFile := range logs {
		if err := c.saveLogFile(tx, jobID, logFile.name, logFile.path); err != nil {
			return err
		}
	}

	return nil
}

func (c *appDB) insertRunningJob(jobName, queueName string, started time.Time) (int64, error) {
	result, err := c.db.Exec(`
		INSERT INTO running_jobs (
			job_name,
			queue_name,
			started
		) VALUES (?, ?, ?)`,
		jobName,
		queueName,
		started,
	)
	if err != nil {
		return 0, err
	}

	return result.LastInsertId()
}

func (c *appDB) finishRunningJob(runningID int64, jobName string, completed CompletedJob, logs []logFile) error {
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if err := c.insertCompletedJob(tx, jobName, completed, logs); err != nil {
		return err
	}

	result, err := tx.Exec(`DELETE FROM running_jobs WHERE id = ?`, runningID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("expected to delete 1 running job row, deleted %d", affected)
	}

	return tx.Commit()
}

func (c *appDB) getRunningJobs() ([]RunningJob, error) {
	rows, err := c.db.Query(`
		SELECT id, job_name, queue_name, started
		FROM running_jobs
		ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var running []RunningJob
	for rows.Next() {
		var rj RunningJob
		if err := rows.Scan(&rj.ID, &rj.JobName, &rj.QueueName, &rj.Started); err != nil {
			return nil, err
		}
		running = append(running, rj)
	}

	return running, rows.Err()
}

// reconcileRunningJobs converts rows left over from a previous process into
// completed jobs. Call it only while holding app.lock: any running_jobs row
// then necessarily belongs to a dead process. It returns the jobs it marked
// as interrupted.
func (c *appDB) reconcileRunningJobs() ([]RunningJob, error) {
	running, err := c.getRunningJobs()
	if err != nil {
		return nil, err
	}
	if len(running) == 0 {
		return nil, nil
	}

	tx, err := c.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	for _, rj := range running {
		completed := CompletedJob{
			Error:      orphanedJobError,
			ExitStatus: interruptedExitStatus,
			Started:    rj.Started,
			Finished:   rj.Started,
		}
		if err := c.insertCompletedJob(tx, rj.JobName, completed, nil); err != nil {
			return nil, err
		}

		if _, err := tx.Exec(`DELETE FROM running_jobs WHERE id = ?`, rj.ID); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return running, nil
}

func (c *appDB) saveLogFile(tx *sql.Tx, jobID int64, logName, path string) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	buf := make([]byte, maxLogBufferSize)
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return err
	}
	buf = buf[:n]

	lineNum := 1
	scanner := bufio.NewScanner(bytes.NewReader(buf))
	// Allow a single line to be as long as the entire log buffer; otherwise
	// the default 64 KiB cap would fail the whole transaction on long lines.
	scanner.Buffer(make([]byte, 0, 64*1024), maxLogBufferSize)
	for scanner.Scan() {
		_, err = tx.Exec(`
			INSERT INTO job_logs (
				completed_job_id,
				log_name,
				line_number,
				line
			) VALUES (?, ?, ?, ?)`,
			jobID,
			logName,
			lineNum,
			scanner.Text(),
		)
		if err != nil {
			return err
		}
		lineNum++
	}
	return scanner.Err()
}

func (c *appDB) getLastCompleted(jobName string) (*CompletedJob, error) {
	var completed CompletedJob
	err := c.db.QueryRow(`
		SELECT
			error,
			exit_status,
			started,
			finished
		FROM completed_jobs
		WHERE job_name = ?
		ORDER BY id DESC LIMIT 1`,
		jobName,
	).Scan(
		&completed.Error,
		&completed.ExitStatus,
		&completed.Started,
		&completed.Finished,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	return &completed, nil
}

func (c *appDB) getJobLogs(jobName string, logName string, limit int) ([]string, error) {
	rows, err := c.db.Query(`
		SELECT line
		FROM (
			SELECT l.line, l.line_number
			FROM job_logs l
			JOIN completed_jobs j ON j.id = l.completed_job_id
			WHERE l.log_name = ?
			AND j.id = (
				SELECT id
				FROM completed_jobs
				WHERE job_name = ?
				ORDER BY id DESC
				LIMIT 1
			)
			ORDER BY l.line_number DESC
			LIMIT ?
		)
		ORDER BY line_number ASC`,
		logName,
		jobName,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}

		lines = append(lines, line)
	}

	return lines, rows.Err()
}
