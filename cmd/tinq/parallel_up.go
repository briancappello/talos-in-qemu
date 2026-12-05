package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/coglative/talos-in-qemu/cluster"
	"github.com/coglative/talos-in-qemu/driverkit"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type configPayload struct {
	secrets  []byte
	endpoint string
}

type readySignal[T any] struct {
	once sync.Once
	done chan struct{}
	val  T
	err  error
}

func newReadySignal[T any]() *readySignal[T] {
	return &readySignal[T]{done: make(chan struct{})}
}

func (s *readySignal[T]) resolve(val T) {
	s.once.Do(func() {
		s.val = val
		close(s.done)
	})
}

func (s *readySignal[T]) fail(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.done)
	})
}

func (s *readySignal[T]) wait(ctx context.Context) (T, error) {
	select {
	case <-s.done:
		return s.val, s.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

type batchMachine struct {
	path            string
	m               *unstructured.Unstructured
	cn              *clusterNetwork
	ocn             *clusterNetwork
	opts            cluster.UpOptions
	joinsTarget     string
	inBatchOwner    *batchMachine
	configReady     *readySignal[configPayload]
	kubeconfigReady *readySignal[[]byte]
}

// linePrefixWriter prefixes every complete line written to w with prefix under
// a shared mutex so concurrent bring-up transcripts remain readable.
type linePrefixWriter struct {
	mu     *sync.Mutex
	w      io.Writer
	prefix string
	buf    bytes.Buffer
}

func (p *linePrefixWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.buf.Write(b)

	for {
		line, err := p.buf.ReadBytes('\n')
		if err != nil {
			// Put back incomplete trailing fragment until '\n' arrives.
			p.buf.Write(line)
			break
		}

		if _, wErr := fmt.Fprintf(p.w, "%s%s", p.prefix, line); wErr != nil {
			return 0, wErr
		}
	}

	return len(b), nil
}

func (p *linePrefixWriter) flush() {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.buf.Len() == 0 {
		return
	}

	_, _ = fmt.Fprintf(p.w, "%s%s\n", p.prefix, p.buf.Bytes())
	p.buf.Reset()
}

// bringUpMany validates a batch of TalosMachine files up front and then brings
// all of them up concurrently, overlapping VM boot, install, and reboot across
// the owner and every joiner.
func bringUpMany(ctx context.Context, d *hvf, paths []string,
	runner func(context.Context, cluster.UpOptions) error) error {
	if len(paths) == 0 {
		return fmt.Errorf("at least one machine file is required")
	}

	if runner == nil {
		runner = cluster.Up
	}

	items := make([]*batchMachine, 0, len(paths))
	byName := make(map[string]*batchMachine, len(paths))
	machines := make([]*unstructured.Unstructured, 0, len(paths))
	var batchSite string

	for _, path := range paths {
		m, err := readMachine(path)
		if err != nil {
			return err
		}

		if err := refuseWrongSubstrate(m, "up"); err != nil {
			return err
		}

		name := m.GetName()
		if _, dup := byName[name]; dup {
			return fmt.Errorf("duplicate machine %q in arguments", name)
		}

		site := driverkit.Str(m, "spec", "site")
		if len(items) == 0 {
			batchSite = site
		} else if site != batchSite {
			return fmt.Errorf("all machines in one `tinq up` must share a site: %s is on %q, but %s is on %q",
				items[0].m.GetName(), batchSite, name, site)
		}

		cn, err := specClusterNetwork(m)
		if err != nil {
			return err
		}

		state, status, err := d.Observe(ctx, m)
		if err != nil {
			return fmt.Errorf("observe %s: %w", name, err)
		}

		opts, err := upOptionsWithJoin(d, m, state, status, false)
		if err != nil {
			return err
		}

		item := &batchMachine{
			path:            path,
			m:               m,
			cn:              cn,
			opts:            opts,
			joinsTarget:     driverkit.Str(m, "spec", "joins"),
			configReady:     newReadySignal[configPayload](),
			kubeconfigReady: newReadySignal[[]byte](),
		}
		items = append(items, item)
		byName[name] = item
		machines = append(machines, m)
	}

	// Pairwise collision checks (host forwards + cluster network segment)
	// before any VM is created.
	for i := range items {
		for j := i + 1; j < len(items); j++ {
			if err := checkMachinePair(items[i].m, items[i].cn, items[j].m, batchSite); err != nil {
				return err
			}
		}
	}

	// Resolve join edges (either against an owner in this batch or an existing
	// brought-up node on disk) and compute owner StoppedMembers excluding peers
	// started by this batch.
	for _, item := range items {
		if item.joinsTarget == "" {
			stopped, err := d.stoppedMembers(ctx, item.m)
			if err != nil {
				return err
			}

			var remaining []string
			for _, s := range stopped {
				if _, inThisBatch := byName[s]; !inThisBatch {
					remaining = append(remaining, s)
				}
			}

			item.opts.StoppedMembers = remaining
			continue
		}

		if owner, ok := byName[item.joinsTarget]; ok {
			if _, err := validateJoinerClusterNetwork("spec.joins", item.m, item.joinsTarget); err != nil {
				return err
			}

			ocn, err := validateJoinPair("spec.joins", item.joinsTarget, item.m.GetName(), item.cn, owner.m)
			if err != nil {
				return err
			}

			item.inBatchOwner = owner
			item.ocn = ocn
			continue
		}

		join, err := vmJoinOptionsChecked(d, item.m, false)
		if err != nil {
			return err
		}

		item.opts.Join = join
	}

	// Refuse join cycles within the batch (e.g. a -> b -> a).
	for _, item := range items {
		seen := map[string]bool{item.m.GetName(): true}
		cur := item.inBatchOwner

		for cur != nil {
			if seen[cur.m.GetName()] {
				return fmt.Errorf("spec.joins cycle involving %s", cur.m.GetName())
			}

			seen[cur.m.GetName()] = true
			cur = cur.inBatchOwner
		}
	}

	// Single aggregate memory check covering running outside VMs + the whole batch.
	if err := d.checkBatchCapacity(machines); err != nil {
		return err
	}

	var outMu sync.Mutex
	batchCtx, cancelBatch := context.WithCancel(ctx)
	defer cancelBatch()

	errs := make([]error, len(items))
	var wg sync.WaitGroup

	for i, item := range items {
		writer := &linePrefixWriter{mu: &outMu, w: os.Stdout, prefix: "[" + item.m.GetName() + "] "}
		opts := item.opts
		opts.Out = writer
		opts.OnConfigured = func(secrets []byte, endpoint string) {
			item.configReady.resolve(configPayload{secrets: secrets, endpoint: endpoint})
		}
		opts.OnKubeconfig = func(kubeconfig []byte) {
			item.kubeconfigReady.resolve(kubeconfig)
		}

		if owner := item.inBatchOwner; owner != nil {
			ocn := item.ocn
			probe := d.probeSegment
			if probe == nil {
				probe = probeSegment
			}

			opts.Join = &cluster.JoinOptions{
				WaitConfig: func(waitCtx context.Context) ([]byte, string, error) {
					cfg, err := owner.configReady.wait(waitCtx)
					return cfg.secrets, cfg.endpoint, err
				},
				WaitKubeconfig: func(waitCtx context.Context) ([]byte, error) {
					kc, err := owner.kubeconfigReady.wait(waitCtx)
					if err != nil {
						return nil, err
					}

					if ocn != nil {
						group, port := ocn.multicast(batchSite)
						if err := probe(group, port, ocn.Address); err != nil {
							return nil, fmt.Errorf("cluster network %q: %w", item.cn.Name, err)
						}
					}

					return kc, nil
				},
			}
		}

		wg.Add(1)
		go func(idx int, bm *batchMachine, uo cluster.UpOptions, pw *linePrefixWriter) {
			defer wg.Done()
			defer pw.flush()

			err := runner(batchCtx, uo)
			if err != nil {
				errs[idx] = fmt.Errorf("%s: %w", bm.m.GetName(), err)
				bm.configReady.fail(errs[idx])
				bm.kubeconfigReady.fail(errs[idx])
				cancelBatch()
				return
			}

			// Ensure dependents never hang if runner completed without triggering callbacks.
			bm.configReady.fail(fmt.Errorf("%s finished without producing cluster config", bm.m.GetName()))
			bm.kubeconfigReady.fail(fmt.Errorf("%s finished without producing kubeconfig", bm.m.GetName()))
		}(i, item, opts, writer)
	}

	wg.Wait()

	// Prefer reporting an owner failure over a downstream joiner cancellation.
	for i, item := range items {
		if errs[i] != nil && item.inBatchOwner == nil {
			return errs[i]
		}
	}

	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}
