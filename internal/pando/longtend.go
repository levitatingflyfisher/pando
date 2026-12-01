package pando

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A long run builds a backlog of nodes over hours: the night's step in the
// auto tend, and `tend --wait` by hand. It differs from tend in four ways.
// It lets go of the store during each model call, so a hook still saves
// the chat. It waits in the allotment queue for the card before each call,
// up to CardWait, and past it ends with a plain reason. A model call that
// fails or runs past its wall time delays its node and never clips it; the
// run goes on with the next store, and two failures in a row end it. And
// MaxCalls caps the model calls of the whole run; what is left waits for
// the next run.

// LongOpts is what a long run needs.
type LongOpts struct {
	// Dir is the store; its branches are built after it.
	Dir string
	S   Summarizer
	// MaxCalls caps the model calls of the run, a re-ask for a shorter
	// line included; 0 is no cap. It is checked before each node, so one
	// node may take its re-asks past it.
	MaxCalls int
	// CardWait is how long to wait in the queue for the card before each
	// call. 0 only looks (the admission).
	CardWait time.Duration
	Now      func() time.Time
	// LockWait is how long to wait for another writer of a store. It
	// defaults to 20 seconds.
	LockWait time.Duration
	// Workers is how many independent stores (the root store and its
	// branches) are tended at once. 0 or 1 runs one store at a time, in
	// order. Higher values shard strictly by SubStore so each store has
	// at most one writer at a time, preserving sequential leaf order per
	// Chat.
	Workers int
	// Mode overrides the store's prompt mode ("chat" or "corpus"). Empty
	// uses StoreMode(Dir).
	Mode string
	// Progress, when set, is told of each node written.
	Progress func(id NodeID, took time.Duration, spent int)
	// Keep, when set, gets each line the model made, with its job and the
	// branch path ("" for the store).
	Keep func(rel string, j Job, line string)
}

// LongResult is what a long run did. Stopped says why it ended early, ""
// when it built everything it could.
type LongResult struct {
	Built, Calls, Clipped, Failed, Pending int
	Stopped                                string
}

// longFailStop is how many model failures in a row end a long run: one
// is a node, two is the model.
const longFailStop = 2

// TendLong runs a long build over the store in o.Dir and its branches.
func TendLong(ctx context.Context, o LongOpts) (LongResult, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.LockWait <= 0 {
		o.LockWait = 20 * time.Second
	}
	if lease, lerr := AcquireWriterLease(o.Dir, "pando tend"); lerr == nil {
		defer lease.Close()
	}
	var res LongResult
	// A long run waits on the same node for a model server that is loading
	// or restarting: that is not a failure of the model.
	if w, ok := o.S.(interface{ SetNotReadyWait(time.Duration) }); ok {
		w.SetNotReadyWait(LongNotReadyWait)
	}
	applyStoreMode(o.S, o.Dir, o.Mode)
	stores := append([]SubStore{{Rel: "", Dir: o.Dir}}, SubStores(o.Dir)...)
	if o.Workers > 1 && len(stores) > 1 {
		return tendLongWorkers(ctx, o, stores), nil
	}
	run := &tendRun{wait: o.CardWait, progress: o.Progress}
	fails, locked := 0, 0
stores:
	for _, ss := range stores {
		rel := ss.Rel
		run.keep = nil
		if o.Keep != nil {
			run.keep = func(j Job, line string) { o.Keep(rel, j, line) }
		}
		c, openErr := OpenWait(ctx, Config{Dir: ss.Dir, Now: o.Now}, o.LockWait)
		if openErr != nil {
			if ctx.Err() != nil {
				res.Stopped = "stopped before the end"
				break stores
			}
			if errors.Is(openErr, ErrLocked) {
				locked++
				continue stores
			}
			res.Failed++
			fails++
			if fails >= longFailStop {
				res.Stopped = fmt.Sprintf("the model failed %d times in a row: %s", fails, clipErr(openErr))
				break stores
			}
			continue stores
		}
		for {
			if ctx.Err() != nil {
				res.Stopped = "stopped before the end"
				c.Close()
				break stores
			}
			if o.MaxCalls > 0 && run.spent >= o.MaxCalls {
				res.Stopped = fmt.Sprintf("the cap of %d model calls", o.MaxCalls)
				c.Close()
				break stores
			}
			more, err := tendOneChat(ctx, c, o.S, run)
			if run.held {
				res.Stopped = fmt.Sprintf("the card stayed busy for %s", o.CardWait)
				c.Close()
				break stores
			}
			if err != nil {
				c.Close()
				if ctx.Err() != nil {
					res.Stopped = "stopped before the end"
					break stores
				}
				if errors.Is(err, ErrLocked) {
					locked++
					continue stores // another writer has it: its nodes wait
				}
				// A model outage, a timeout or a store this run cannot read:
				// the node waits, unclipped.
				res.Failed++
				fails++
				if fails >= longFailStop {
					res.Stopped = fmt.Sprintf("the model failed %d times in a row: %s", fails, clipErr(err))
					break stores
				}
				continue stores // the node waits; the next store goes on
			}
			fails = 0
			if run.calls >= ClipStopAfter && run.clipped == run.calls {
				res.Stopped = ErrAllClipped.Error()
				c.Close()
				break stores
			}
			if !more {
				c.Close()
				continue stores
			}
		}
	}
	// A store left for a failed call or a held lock is not visited again in
	// this run. The run says so, so it never ends as if the backlog were
	// built: a drain under Restart=on-failure starts again.
	switch {
	case res.Stopped != "":
	case locked > 0:
		res.Stopped = fmt.Sprintf("another process kept a store open past %s (%d times); its nodes wait", o.LockWait, locked)
	case res.Failed == 1:
		res.Stopped = "1 model call failed; its node waits"
	case res.Failed > 1:
		res.Stopped = fmt.Sprintf("%d model calls failed; their nodes wait", res.Failed)
	}
	return finishLong(&res, run, o.Dir), nil
}

func finishLong(res *LongResult, run *tendRun, dir string) LongResult {
	res.Built, res.Calls, res.Clipped = run.built, run.spent, run.clipped
	if n, err := pendingAll(dir); err == nil {
		res.Pending = n
	}
	return *res
}

// tendLongWorkers drains independent stores (root and branches) across up
// to o.Workers goroutines. Each store is claimed by at most one worker and
// drained strictly sequentially in queue order, so cutNodes() never sees
// out-of-order gaps in any Chat.
func tendLongWorkers(ctx context.Context, o LongOpts, stores []SubStore) LongResult {
	workers := o.Workers
	if workers > len(stores) {
		workers = len(stores)
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	cs, counts := o.S.(interface{ CallsMade() int })
	startCalls := 0
	if counts {
		startCalls = cs.CallsMade()
	}

	rawNow := o.Now
	var nowMu sync.Mutex
	safeNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return rawNow()
	}

	var cbMu sync.Mutex
	var (
		stateMu       sync.Mutex
		cond          = sync.NewCond(&stateMu)
		built         int
		calls         int
		clipped       int
		failed        int
		locked        int
		consecFails   int
		fallbackSpent int
		inflight      int
		stopped       string
	)
	currentSpent := func() int {
		if counts {
			return cs.CallsMade() - startCalls
		}
		return fallbackSpent
	}
	stopWake := context.AfterFunc(runCtx, func() {
		stateMu.Lock()
		cond.Broadcast()
		stateMu.Unlock()
	})
	defer stopWake()

	storeCh := make(chan SubStore, len(stores))
	for _, ss := range stores {
		storeCh <- ss
	}
	close(storeCh)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ss := range storeCh {
				rel := ss.Rel
				var chat *Chat
				closeChat := func() {
					if chat != nil {
						chat.Close()
						chat = nil
					}
				}
				for {
					stateMu.Lock()
					for {
						if ctx.Err() != nil {
							if stopped == "" {
								stopped = "stopped before the end"
							}
							cancelRun()
							stateMu.Unlock()
							closeChat()
							return
						}
						if stopped != "" || runCtx.Err() != nil {
							stateMu.Unlock()
							closeChat()
							return
						}
						if o.MaxCalls > 0 {
							if currentSpent() >= o.MaxCalls {
								stopped = fmt.Sprintf("the cap of %d model calls", o.MaxCalls)
								cancelRun()
								cond.Broadcast()
								stateMu.Unlock()
								closeChat()
								return
							}
							if currentSpent()+inflight >= o.MaxCalls {
								cond.Wait()
								continue
							}
						}
						inflight++
						break
					}
					stateMu.Unlock()

					local := &tendRun{wait: o.CardWait}
					if o.Progress != nil {
						local.progress = func(id NodeID, took time.Duration, _ int) {
							stateMu.Lock()
							sp := currentSpent()
							if !counts {
								sp += local.spent
							}
							stateMu.Unlock()
							cbMu.Lock()
							o.Progress(id, took, sp)
							cbMu.Unlock()
						}
					}
					if o.Keep != nil {
						local.keep = func(j Job, line string) {
							cbMu.Lock()
							o.Keep(rel, j, line)
							cbMu.Unlock()
						}
					}

					var (
						more bool
						err  error
					)
					if chat == nil {
						chat, err = OpenWait(runCtx, Config{Dir: ss.Dir, Now: safeNow}, o.LockWait)
					}
					if err == nil {
						more, err = tendOneChat(runCtx, chat, o.S, local)
					}
					if err != nil || !more || local.held {
						closeChat()
					}

					stateMu.Lock()
					inflight--
					built += local.built
					calls += local.calls
					clipped += local.clipped
					if !counts {
						fallbackSpent += local.spent
					}
					stopAll := false
					nextStore := false
					switch {
					case local.held:
						if stopped == "" {
							stopped = fmt.Sprintf("the card stayed busy for %s", o.CardWait)
						}
						cancelRun()
						stopAll = true
					case err != nil:
						if ctx.Err() != nil {
							if stopped == "" {
								stopped = "stopped before the end"
							}
							cancelRun()
							stopAll = true
						} else if runCtx.Err() != nil {
							stopAll = true
						} else if errors.Is(err, ErrLocked) {
							locked++
							nextStore = true
						} else {
							failed++
							consecFails++
							if consecFails >= longFailStop {
								if stopped == "" {
									stopped = fmt.Sprintf("the model failed %d times in a row: %s", consecFails, clipErr(err))
								}
								cancelRun()
								stopAll = true
							} else {
								nextStore = true
							}
						}
					default:
						if local.calls > 0 {
							consecFails = 0
						}
						if calls >= ClipStopAfter && clipped == calls {
							if stopped == "" {
								stopped = ErrAllClipped.Error()
							}
							cancelRun()
							stopAll = true
						} else if !more {
							nextStore = true
						}
					}
					cond.Broadcast()
					stateMu.Unlock()

					if stopAll {
						return
					}
					if nextStore {
						break
					}
				}
			}
		}()
	}
	wg.Wait()

	res := LongResult{
		Built:   built,
		Calls:   currentSpent(),
		Clipped: clipped,
		Failed:  failed,
		Stopped: stopped,
	}
	switch {
	case res.Stopped != "":
	case locked > 0:
		res.Stopped = fmt.Sprintf("another process kept a store open past %s (%d times); its nodes wait", o.LockWait, locked)
	case res.Failed == 1:
		res.Stopped = "1 model call failed; its node waits"
	case res.Failed > 1:
		res.Stopped = fmt.Sprintf("%d model calls failed; their nodes wait", res.Failed)
	}
	if n, err := pendingAll(o.Dir); err == nil {
		res.Pending = n
	}
	return res
}

// cliTendLong is `tend --wait`: a long run that lets go of the store during
// each call, waits for the card, goes on past a failed node and stops
// cleanly on SIGINT or SIGTERM, so the card's claim is released. --max caps
// its model calls. It prints counts only.
func cliTendLong(env CLIEnv, data, dir string, f cliFlags, s Summarizer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	o := LongOpts{Dir: dir, S: s, MaxCalls: f.max, CardWait: CardWait, Now: env.Now, Workers: f.workers, Mode: f.mode}
	if !f.quiet {
		o.Progress = progressTo(env.Err)
	}
	if f.keepPairs {
		k, err := openPairs(data, f.store, env.Now)
		if err != nil {
			fmt.Fprintln(env.Err, err)
			return 1
		}
		defer k.close()
		o.Keep = k.keep
		fmt.Fprintf(env.Err, "keeping each (source, line) pair in %s\n", k.path)
	}
	res, err := TendLong(ctx, o)
	fmt.Fprintf(env.Out, "built: %d, fell back to clipped: %d, model calls: %d, failed nodes: %d\npending: %d\n",
		res.Built, res.Clipped, res.Calls, res.Failed, res.Pending)
	if err != nil {
		fmt.Fprintf(env.Err, "tend stopped: %v\n", err)
		return 1
	}
	if res.Stopped == "" {
		return 0
	}
	fmt.Fprintf(env.Err, "tend stopped: %s. The rest stays pending.\n", res.Stopped)
	if strings.HasPrefix(res.Stopped, "the cap of") || ctx.Err() != nil {
		return 0
	}
	return 1
}

// cliTendWorkers runs `tend --workers N` (without --wait) sharded strictly
// across independent stores (root and branches) with CardWait 0.
func cliTendWorkers(env CLIEnv, dir string, f cliFlags, s Summarizer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	o := LongOpts{Dir: dir, S: s, MaxCalls: f.max, CardWait: 0, Now: env.Now, Workers: f.workers, Mode: f.mode}
	if !f.quiet {
		o.Progress = progressTo(env.Err)
	}
	res, err := TendLong(ctx, o)
	run := &tendRun{built: res.Built, clipped: res.Clipped, spent: res.Calls}
	if err == nil && res.Stopped != "" && !strings.HasPrefix(res.Stopped, "the cap of") && ctx.Err() == nil {
		if res.Stopped == ErrAllClipped.Error() {
			err = ErrAllClipped
		} else {
			err = errors.New(res.Stopped)
		}
	}
	return finishTend(env, run, res.Pending, err, "")
}

// PairsDir is where `tend --wait --keep-pairs` keeps its pairs, under
// <data home>/pando: one JSONL file per store, never in a store and never
// printed. Each line is one model line and what it was made from, for a
// later distillation.
const PairsDir = "pairs"

type pairKeeper struct {
	mu          sync.Mutex
	path, store string
	f           *os.File
	now         func() time.Time
}

func openPairs(data, store string, now func() time.Time) (*pairKeeper, error) {
	dir := filepath.Join(data, "pando", PairsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, store+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &pairKeeper{path: path, store: store, f: f, now: now}, nil
}

func (k *pairKeeper) keep(rel string, j Job, line string) {
	op, source := "compress", j.Msg.Text
	if j.ID.L > 0 {
		op, source = "merge", unclip(j.Left)+"\n"+unclip(j.Right)
	}
	branch := strings.TrimSuffix(strings.TrimPrefix(rel, BranchesDir+"/"), "/")
	k.mu.Lock()
	defer k.mu.Unlock()
	b, err := encodeLine(map[string]any{"at": k.now().UTC().Format(DateLayout), "store": k.store,
		"branch": branch, "node": j.ID.Name(), "op": op, "cap": j.Limit, "source": source, "line": line})
	if err == nil {
		k.f.Write(b)
	}
}

func (k *pairKeeper) close() { k.f.Close() }
