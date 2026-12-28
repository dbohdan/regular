package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/fatih/color"
	"github.com/gofrs/flock"
	"golang.org/x/term"

	"dbohdan.com/denv"
)

func (s *StatusCmd) Run(config Config) error {
	width := getTermWidth()
	separator := strings.Repeat("-", width)

	jobs := newJobScheduler()

	err := filepath.Walk(config.ConfigRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if !info.IsDir() && filepath.Base(path) == jobConfigFileName {
			_, _, err := jobs.update(config.ConfigRoot, path)
			if err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("error looking for jobs in config dir: %v", err)
	}

	db, err := openAppDB(config.StateRoot)
	if err != nil {
		return err
	}
	defer db.close()

	runningJobs, err := db.getRunningJobs()
	if err != nil {
		return fmt.Errorf("error getting running jobs: %w", err)
	}
	lockHeld, lockKnown := daemonLockHeld(config.StateRoot)

	runningByName := make(map[string][]RunningJob)
	for _, rj := range runningJobs {
		runningByName[rj.JobName] = append(runningByName[rj.JobName], rj)
	}

	secret := regexp.MustCompile(secretRegexp)

	seenNames := make(map[string]struct{})

	// We iterate over a copy of selectedNames instead of the keys of jobs.byName to preserve order.
	selectedNames := s.JobNames[:]
	if len(selectedNames) == 0 {
		for name := range jobs.byName {
			selectedNames = append(selectedNames, name)
		}

		slices.Sort(selectedNames)
	}

	for i, name := range selectedNames {
		job, ok := jobs.byName[name]
		if !ok {
			continue
		}

		_, seen := seenNames[name]
		if seen {
			continue
		}
		seenNames[name] = struct{}{}

		osEnv := denv.OS()
		for _, key := range job.Env.Keys() {
			if osValue, ok := osEnv[key]; ok && osValue == job.Env[key] {
				delete(job.Env, key)
				continue
			}

			if secret.MatchString(key) {
				job.Env[key] = redactedValue
			}
		}

		color.Set(color.Bold)
		fmt.Println(name)
		color.Unset()

		fmt.Println("    duplicate:", boolYesNo(job.Duplicate))
		fmt.Println("    enable:", boolYesNo(job.Enable))

		if len(job.Env) == 0 {
			fmt.Println("    env: none")
		} else {
			fmt.Println("    env:")
			for _, k := range job.Env.Keys() {
				fmt.Printf("        %v: %v\n", k, job.Env[k])
			}
		}

		fmt.Println("    jitter:", formatDuration(job.Jitter))
		fmt.Println("    log:", boolYesNo(job.Log))
		fmt.Println("    queue:", job.QueueName())

		if rows := runningByName[job.Name]; len(rows) > 0 {
			for _, rj := range rows {
				note := ""
				if lockKnown && !lockHeld {
					note = " (stale; daemon not running)"
				}
				if rj.QueueName != "" && rj.QueueName != job.QueueName() {
					fmt.Printf("    running: yes since %s (queue %s)%s\n", rj.Started.Format(timestampFormat), rj.QueueName, note)
				} else {
					fmt.Printf("    running: yes since %s%s\n", rj.Started.Format(timestampFormat), note)
				}
			}
		} else {
			fmt.Println("    running: no")
		}
		fmt.Println()

		completed, err := db.getLastCompleted(job.Name)
		if err != nil {
			return fmt.Errorf("error getting last completed job %q: %w", name, err)
		}

		if completed == nil {
			fmt.Println("    last started:  unknown")
			fmt.Println("    last finished: unknown")
			fmt.Println("    exit status: unknown")
		} else {
			fmt.Println("    last started: ", completed.Started.Format(timestampFormat))
			fmt.Println("    last finished:", completed.Finished.Format(timestampFormat))
			fmt.Println("    exit status:", completed.ExitStatus)
		}

		fmt.Println("    logs:")

		stdoutLines, err := db.getJobLogs(name, "stdout", s.LogLines)
		if err != nil {
			return fmt.Errorf("error loading stdout for job %q: %w", name, err)
		}
		if len(stdoutLines) == 0 {
			fmt.Println("        stdout: empty")
		} else {
			fmt.Println("        stdout:")
			fmt.Println(separator)
			for _, line := range stdoutLines {
				fmt.Println(line)
			}
			fmt.Println(separator)
		}

		stderrLines, err := db.getJobLogs(name, "stderr", s.LogLines)
		if err != nil {
			return fmt.Errorf("error loading stderr for job %q: %w", name, err)
		}
		if len(stderrLines) == 0 {
			fmt.Println("        stderr: empty")
		} else {
			fmt.Println("        stderr:")
			fmt.Println(separator)
			for _, line := range stderrLines {
				fmt.Println(line)
			}
			fmt.Println(separator)
		}

		if i != len(selectedNames)-1 {
			fmt.Println()
		}
	}

	return nil
}

func getTermWidth() int {
	if w, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
		return w
	}

	return 80
}

// daemonLockHeld reports whether the daemon currently holds app.lock. It
// probes non-blockingly and never creates the state directory. The second
// return value is false if the lock state could not be determined.
func daemonLockHeld(stateRoot string) (held bool, known bool) {
	lockPath := filepath.Join(stateRoot, appLockFileName)
	if _, err := os.Stat(lockPath); err != nil {
		if os.IsNotExist(err) {
			return false, true
		}
		return false, false
	}

	fileLock := flock.New(lockPath)
	locked, err := fileLock.TryLock()
	if err != nil {
		return false, false
	}
	if locked {
		_ = fileLock.Unlock()
		return false, true
	}
	return true, true
}
