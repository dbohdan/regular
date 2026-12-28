package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"dbohdan.com/denv"
)

type jobScheduler struct {
	byName map[string]JobConfig
	// entries holds the load state of each job: the file digests of its
	// last successful load and, if the latest attempt failed, its error.
	entries map[string]*jobEntry

	configRoot string

	mu     sync.RWMutex
	scanMu sync.Mutex

	stopOnce sync.Once
	stopCh   chan struct{}
}

type envFileState struct {
	sum    [sha256.Size]byte
	exists bool
}

// jobLoadKey identifies the inputs a job was last loaded from: global.env,
// its config.star, and its optional job.env.
type jobLoadKey struct {
	global envFileState
	config [sha256.Size]byte
	jobEnv envFileState
}

type jobEntry struct {
	// key of the last successful load
	key jobLoadKey
	// failed records that the latest attempt failed, along with the key
	// and message of that attempt.
	failed    bool
	failedKey jobLoadKey
	lastErr   string
}

type updateJobsResult int

const (
	jobsNoChanges updateJobsResult = iota
	jobsAddedNew
	jobsUpdated
)

func newJobScheduler() *jobScheduler {
	return &jobScheduler{
		byName:  make(map[string]JobConfig),
		entries: make(map[string]*jobEntry),
		stopCh:  make(chan struct{}),
	}
}

// newJobSchedulerFor returns a scheduler that scans the given config root.
func newJobSchedulerFor(configRoot string) *jobScheduler {
	jsc := newJobScheduler()
	jsc.configRoot = configRoot
	return jsc
}

func (jsc *jobScheduler) addDueJobsToQueue(runner *jobRunner, t time.Time) error {
	jsc.mu.RLock()
	defer jsc.mu.RUnlock()

	for name, job := range jsc.byName {
		err := job.addToQueueIfDue(runner, t)
		if err != nil {
			return newJobError(name, fmt.Errorf("scheduling error: %w", err))
		}
	}

	return nil
}

func (jsc *jobScheduler) stop() {
	jsc.stopOnce.Do(func() {
		if jsc.stopCh != nil {
			close(jsc.stopCh)
		}
	})
}

func (jsc *jobScheduler) stopped() <-chan struct{} {
	if jsc.stopCh == nil {
		return nil
	}
	return jsc.stopCh
}

func (jsc *jobScheduler) schedule(runner *jobRunner) error {
	ticker := time.NewTicker(scheduleInterval)
	defer ticker.Stop()

	current := time.Now()
	var last time.Time

	err := jsc.addDueJobsToQueue(runner, current)
	if err != nil {
		return err
	}

	for {
		select {
		case <-jsc.stopped():
			return nil
		case <-ticker.C:
		}

		last = current
		current = time.Now()

		// Account for missed time.
		// Do not run missed jobs if more than maxMissedTime has elapsed.
		// On an overloaded system, the ticker can miss a minute.
		// For example, this may happen because Regular was swapped out.
		// It would prevent Regular from running jobs scheduled for that minute and that minute alone.
		// The purpose of this approach is to catch up on missed jobs.
		// However, we should run days' worth of missed jobs after system hibernation.
		if current.Sub(last) > maxMissedTime {
			last = current
		}

		for t := last; t.Before(current); t = t.Add(time.Minute) {
			err := jsc.addDueJobsToQueue(runner, t)
			if err != nil {
				return err
			}
		}
	}
}

// scanLoop rescans the config directory every scanInterval.
func (jsc *jobScheduler) scanLoop() {
	ticker := time.NewTicker(scanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-jsc.stopped():
			return
		case <-ticker.C:
			if _, err := jsc.scan(jsc.configRoot); err != nil {
				log.Printf("Failed to scan config directory: %v", err)
			}
		}
	}
}

// readTrackedFile returns the contents of path and whether it exists.
// A missing file is not an error.
func readTrackedFile(path string) ([]byte, envFileState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, envFileState{exists: false}, nil
		}
		return nil, envFileState{}, err
	}

	return data, envFileState{sum: sha256.Sum256(data), exists: true}, nil
}

// scan compares the files in configRoot with the last loaded state and
// updates the job table. It returns the names of the jobs currently loaded.
// A failed scan leaves the job table unchanged. A job is removed only when a
// complete scan finds its config file gone; jobs whose files are unchanged
// are not evaluated again.
func (jsc *jobScheduler) scan(configRoot string) ([]string, error) {
	jsc.scanMu.Lock()
	defer jsc.scanMu.Unlock()

	jsc.mu.RLock()
	oldEntries := make(map[string]*jobEntry, len(jsc.entries))
	for name, entry := range jsc.entries {
		oldEntries[name] = entry
	}
	oldJobs := make(map[string]JobConfig, len(jsc.byName))
	for name, job := range jsc.byName {
		oldJobs[name] = job
	}
	jsc.mu.RUnlock()

	// Discover job configs. Any failure here is a failed scan: it authorizes
	// neither additions nor removals.
	configPaths := make(map[string][]string)
	err := filepath.Walk(configRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && filepath.Base(path) == jobConfigFileName {
			name := jobNameFromPath(path)
			configPaths[name] = append(configPaths[name], path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("error scanning config directory: %w", err)
	}

	// Read and parse global.env once per scan. A missing file is valid; a
	// read or parse error leaves all jobs on their last good configurations.
	globalEnvPath := filepath.Join(configRoot, globalEnvFileName)
	globalEnvBytes, globalEnvState, err := readTrackedFile(globalEnvPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read global env file: %w", err)
	}

	baseEnv := denv.OS()
	if globalEnvState.exists {
		parsed, err := denv.Parse(bytes.NewReader(globalEnvBytes), true, baseEnv)
		if err != nil {
			return nil, fmt.Errorf("failed to load global env file: %w", err)
		}
		baseEnv = denv.Merge(baseEnv, parsed)
	}

	names := make([]string, 0, len(configPaths))
	for name := range configPaths {
		names = append(names, name)
	}
	slices.Sort(names)

	newEntries := make(map[string]*jobEntry, len(oldEntries))
	newJobs := make(map[string]JobConfig, len(oldJobs))
	for name, job := range oldJobs {
		newJobs[name] = job
	}
	for name, entry := range oldEntries {
		newEntries[name] = entry
	}

	for _, name := range names {
		// recordFailure keeps the job's existing configuration (if any) and
		// remembers the failure, logging it once per distinct error and key.
		recordFailure := func(key jobLoadKey, errMsg string) {
			entry := &jobEntry{failed: true, failedKey: key, lastErr: errMsg}
			old := oldEntries[name]
			if old == nil || !old.failed || old.failedKey != key || old.lastErr != errMsg {
				logJobPrintf(name, "%s", errMsg)
			}
			newEntries[name] = entry
		}

		paths := configPaths[name]
		if len(paths) > 1 {
			slices.Sort(paths)
			recordFailure(jobLoadKey{global: globalEnvState},
				fmt.Sprintf("multiple config files for job %q: %s", name, strings.Join(paths, ", ")))
			continue
		}

		jobPath := paths[0]

		configBytes, _, readErr := readTrackedFile(jobPath)
		if readErr != nil || configBytes == nil {
			if readErr == nil {
				readErr = fmt.Errorf("config file disappeared")
			}
			recordFailure(jobLoadKey{global: globalEnvState},
				fmt.Sprintf("failed to read job config: %v", readErr))
			continue
		}
		configSum := sha256.Sum256(configBytes)

		jobDirPath := jobDir(jobPath)
		jobEnvPath := filepath.Join(jobDirPath, jobEnvFileName)
		jobEnvBytes, jobEnvState, readErr := readTrackedFile(jobEnvPath)
		if readErr != nil {
			recordFailure(jobLoadKey{global: globalEnvState, config: configSum},
				fmt.Sprintf("failed to read job env file: %v", readErr))
			continue
		}

		key := jobLoadKey{
			global: globalEnvState,
			config: configSum,
			jobEnv: jobEnvState,
		}

		old := oldEntries[name]
		if old != nil && !old.failed && old.key == key {
			// Inputs are unchanged since the last successful load.
			continue
		}

		job, loadErr := func() (JobConfig, error) {
			env := denv.Merge(baseEnv)
			if jobEnvState.exists {
				parsed, err := denv.Parse(bytes.NewReader(jobEnvBytes), true, env)
				if err != nil {
					return JobConfig{}, fmt.Errorf("failed to load job env file: %v", err)
				}
				env = denv.Merge(env, parsed)
			}
			env[jobDirEnvVar] = jobDirPath

			job, err := loadJobSource(env, jobPath, configBytes)
			if err != nil {
				return JobConfig{}, fmt.Errorf("failed to load job: %v", err)
			}

			return job, nil
		}()

		if loadErr != nil {
			recordFailure(key, fmt.Sprintf("error loading job: %v", loadErr))
			continue
		}

		newEntries[name] = &jobEntry{key: key}
		if _, existed := oldJobs[name]; existed {
			logJobPrintf(name, "Updated job")
		} else {
			logJobPrintf(name, "Added job")
		}
		newJobs[name] = job
	}

	// Remove jobs and load records whose config file was not found in this
	// complete scan.
	removed := []string{}
	for name := range oldJobs {
		if _, discovered := configPaths[name]; !discovered {
			removed = append(removed, name)
		}
	}
	for name := range oldEntries {
		if _, discovered := configPaths[name]; !discovered {
			delete(newEntries, name)
		}
	}
	slices.Sort(removed)
	for _, name := range removed {
		delete(newJobs, name)
		logJobPrintf(name, "Removed job because config file is gone")
	}

	jsc.mu.Lock()
	jsc.byName = newJobs
	jsc.entries = newEntries
	jsc.mu.Unlock()

	loaded := make([]string, 0, len(newJobs))
	for name := range newJobs {
		loaded = append(loaded, name)
	}
	slices.Sort(loaded)

	return loaded, nil
}

// refresh rescans the config directory immediately and reports a scan error.
func (jsc *jobScheduler) refresh() error {
	_, err := jsc.scan(jsc.configRoot)
	return err
}

// loadError returns the error of the most recent failed load for name, if any.
func (jsc *jobScheduler) loadError(name string) string {
	jsc.mu.RLock()
	defer jsc.mu.RUnlock()

	entry, ok := jsc.entries[name]
	if !ok || !entry.failed {
		return ""
	}

	return entry.lastErr
}

func (jsc *jobScheduler) update(configRoot, jobPath string) (updateJobsResult, *JobConfig, error) {
	jobDir := jobDir(jobPath)
	jobName := jobNameFromPath(jobPath)

	env := denv.OS()
	globalEnvPath := filepath.Join(configRoot, globalEnvFileName)
	jobEnvPath := filepath.Join(jobDir, jobEnvFileName)

	for _, envItem := range []struct {
		name string
		path string
	}{
		{name: "global", path: globalEnvPath},
		{name: "job", path: jobEnvPath},
	} {
		newEnv, err := denv.Load(envItem.path, true, env)
		if err == nil {
			env = denv.Merge(env, newEnv)
		} else if !os.IsNotExist(err) {
			return jobsNoChanges, nil, fmt.Errorf("failed to load %s env file: %v", envItem.name, err)
		}
	}

	env[jobDirEnvVar] = jobDir

	job, err := loadJob(env, jobPath)
	if err != nil {
		return jobsNoChanges, nil, fmt.Errorf("failed to load job: %v", err)
	}

	jsc.mu.Lock()
	_, exists := jsc.byName[jobName]
	jsc.byName[jobName] = job
	jsc.mu.Unlock()

	if exists {
		return jobsUpdated, &job, nil
	}

	return jobsAddedNew, &job, nil
}

func (jsc *jobScheduler) remove(name string) error {
	jsc.mu.Lock()
	defer jsc.mu.Unlock()

	_, exists := jsc.byName[name]
	if !exists {
		return fmt.Errorf("failed to find job to remove: %v", name)
	}

	delete(jsc.byName, name)
	delete(jsc.entries, name)
	return nil
}
