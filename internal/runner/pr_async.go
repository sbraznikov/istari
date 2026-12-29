package runner

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

type publication struct {
	prs                     *PullRequests
	title, body, head, tree string
}

// QueuePR transfers a captured proposal to the daemon after the harness exits.
func (r *Runner) QueuePR(ctx context.Context, prs *PullRequests, run Run, title, body string) error {
	if err := CheckDescription(body); err != nil {
		return err
	}
	if run.Role != "implementer" || prs == nil {
		return fmt.Errorf("pr: an active implementer and a PR service are required")
	}
	head, err := gitOut(ctx, run.Dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	tree, err := captureRecoveryContent(ctx, run.Dir)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ready := r.handoff[run.ID]
	if ready == nil || r.pending[run.ID] != nil {
		return fmt.Errorf("pr: run is inactive or already submitted")
	}
	if _, err := r.runs.Yield(ctx, run.ID, "queued PR verification"); err != nil {
		return err
	}
	if r.pending == nil {
		r.pending = make(map[string]*publication)
	}
	r.pending[run.ID] = &publication{prs, title, body, head, tree}
	close(ready)
	return nil
}

// verifyPR owns the claim without an agent slot or an agent timeout (7.7).
func (r *Runner) verifyPR(ctx context.Context, run Run, lease core.Lease, job *publication) {
	bg := context.WithoutCancel(ctx)
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() {
		if err := r.tasks.Release(bg, lease); err != nil {
			log.Printf("istari: release PR task %s: %v", lease.Task, err)
		}
	}()
	renew := func() error {
		tk, err := r.tickets.Get(work, run.Ticket)
		if err != nil {
			return err
		}
		if tk.Hold != "" || tk.State.Finished() {
			return fmt.Errorf("pr: ticket is held or finished")
		}
		next, err := r.tasks.Renew(work, lease)
		if err == nil {
			lease = next
		}
		return err
	}
	if err := renew(); err != nil {
		log.Printf("istari: PR task %s: %v", run.Task, err)
		return
	}
	result := make(chan string, 1)
	go func() {
		pr, err := job.prs.open(work, run, job.title, job.body, job)
		if err != nil {
			result <- "PR verification failed. Fix the cause before submitting again. " + err.Error()
			return
		}
		result <- "PR verification succeeded. Submit completion evidence for " + pr.URL + " without opening it again."
	}()
	tick := time.NewTicker(r.opts.Lease / 3)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			if err := renew(); err != nil {
				cancel()
				<-result
				log.Printf("istari: PR task %s: %v", run.Task, err)
				return
			}
		case <-ctx.Done():
			cancel()
			<-result
			return
		case note := <-result:
			ref, err := tickets.ParseRef(run.Ticket)
			if err == nil {
				err = r.opts.Journal.Append(bg, ref, journal.Entry{Actor: "system", Kind: journal.Note, ID: run.ID + "-verification", Text: note})
			}
			if err != nil {
				log.Printf("istari: record PR result %s: %v", run.ID, err)
			}
			return
		}
	}
}
