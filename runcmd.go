package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"

	"github.com/vmihailenco/msgpack/v5"
)

func (r *RunCmd) Run(config Config) error {
	socketPath, err := defaultSocketPath()
	if err != nil {
		return fmt.Errorf("failed to resolve socket path: %w", err)
	}

	if _, statErr := os.Stat(socketPath); statErr != nil {
		if os.IsNotExist(statErr) {
			return fmt.Errorf("regular is not running (no socket at %s); start it with \"regular start\"", socketPath)
		}
		return fmt.Errorf("failed to stat socket %s: %w", socketPath, statErr)
	}

	// Verify the socket is safe before talking to it; on security failure,
	// error out rather than falling back.
	if err := checkSocketSecurity(socketPath); err != nil {
		return fmt.Errorf("refusing to use socket %s: %w", socketPath, err)
	}

	failed, err := r.runOverSocket(socketPath)
	if err != nil {
		return fmt.Errorf("failed to run over socket %s: %w", socketPath, err)
	}
	if failed {
		return errors.New("one or more jobs failed")
	}

	return nil
}

// runOverSocket dials the daemon for each requested job, streams output
// frames back to stdout/stderr, and reports whether any job failed.
func (r *RunCmd) runOverSocket(socketPath string) (failed bool, err error) {
	for _, jobName := range r.JobNames {
		jobFailed, jobErr := runOneOverSocket(socketPath, jobName, r.Force)
		if jobErr != nil {
			return failed, jobErr
		}
		if jobFailed {
			failed = true
		}
	}
	return failed, nil
}

func runOneOverSocket(socketPath, jobName string, force bool) (failed bool, err error) {
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		return false, fmt.Errorf("failed to connect to %s: %w", socketPath, err)
	}
	defer conn.Close()

	enc := msgpack.NewEncoder(conn)
	if err := enc.Encode(Request{Verb: verbRun, Job: jobName, Force: force}); err != nil {
		return false, fmt.Errorf("failed to send request: %w", err)
	}

	dec := msgpack.NewDecoder(conn)
	for {
		var f Frame
		if err := dec.Decode(&f); err != nil {
			if errors.Is(err, io.EOF) {
				return false, fmt.Errorf("connection closed before exit frame")
			}
			return false, fmt.Errorf("failed to read frame: %w", err)
		}

		switch f.Type {
		case frameStdout:
			os.Stdout.Write(f.Data)
		case frameStderr:
			os.Stderr.Write(f.Data)
		case frameLog:
			logJobPrintf(jobName, "%s", f.Msg)
		case frameExit:
			if f.Error != "" {
				logJobPrintf(jobName, "Error: %s", f.Error)
			}
			return f.Code != 0 || f.Error != "", nil
		default:
			logJobPrintf(jobName, "Unknown frame type %q", f.Type)
		}
	}
}
