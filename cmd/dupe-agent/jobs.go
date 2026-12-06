package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/x-maues/dupevm/agent"
)

// Commands run as jobs: the host starts one, gets an ID back right away, and
// polls with short requests. A snapshot resets every vsock connection, so a
// request that stayed open for the whole command would never get its answer.

// Finished jobs are kept until killed. Past this many, the oldest go.
const maxFinishedJobs = 1000

type job struct {
	id     string
	seq    int
	cancel context.CancelFunc
	done   chan struct{}
	res    agent.ExecResult
}

var jobs = struct {
	sync.Mutex
	m    map[string]*job
	next int
}{m: map[string]*job{}}

func handleStartJob(w http.ResponseWriter, r *http.Request) {
	var req agent.ExecRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Cmd) == 0 {
		http.Error(w, "cmd is empty", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	jobs.Lock()
	jobs.next++
	j := &job{id: "job-" + strconv.Itoa(jobs.next), seq: jobs.next, cancel: cancel, done: make(chan struct{})}
	jobs.m[j.id] = j
	pruneFinished()
	jobs.Unlock()

	go func() {
		j.res = runCommand(ctx, req)
		cancel()
		close(j.done)
	}()
	writeJSON(w, agent.JobStatus{ID: j.id, Running: true})
}

// handleJobStatus waits up to wait_ms for the job to finish, then reports it.
func handleJobStatus(w http.ResponseWriter, r *http.Request) {
	j := lookupJob(w, r)
	if j == nil {
		return
	}
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait_ms"))
	wait = min(max(wait, 0), 10_000)
	t := time.NewTimer(time.Duration(wait) * time.Millisecond)
	defer t.Stop()
	select {
	case <-j.done:
		writeJSON(w, agent.JobStatus{ID: j.id, Result: &j.res})
	case <-t.C:
		writeJSON(w, agent.JobStatus{ID: j.id, Running: true})
	case <-r.Context().Done():
	}
}

// handleKillJob kills a running job's whole process group and forgets it.
func handleKillJob(w http.ResponseWriter, r *http.Request) {
	j := lookupJob(w, r)
	if j == nil {
		return
	}
	j.cancel()
	select {
	case <-j.done:
	case <-time.After(5 * time.Second):
	}
	jobs.Lock()
	delete(jobs.m, j.id)
	jobs.Unlock()
	w.Write([]byte("ok\n"))
}

func lookupJob(w http.ResponseWriter, r *http.Request) *job {
	jobs.Lock()
	j := jobs.m[r.PathValue("id")]
	jobs.Unlock()
	if j == nil {
		http.Error(w, "no job "+r.PathValue("id"), http.StatusNotFound)
	}
	return j
}

// pruneFinished drops the oldest finished jobs once there are too many.
// Callers hold jobs.Mutex.
func pruneFinished() {
	var finished []*job
	for _, j := range jobs.m {
		select {
		case <-j.done:
			finished = append(finished, j)
		default:
		}
	}
	if len(finished) <= maxFinishedJobs {
		return
	}
	// delete the lowest sequence numbers, i.e. the oldest
	for len(finished) > maxFinishedJobs {
		oldest := 0
		for i, j := range finished {
			if j.seq < finished[oldest].seq {
				oldest = i
			}
		}
		delete(jobs.m, finished[oldest].id)
		finished = append(finished[:oldest], finished[oldest+1:]...)
	}
}
