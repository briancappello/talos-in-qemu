package main

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coglative/talos-in-qemu/cluster"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func writeMachineYAML(t *testing.T, path string, m *unstructured.Unstructured) string {
	t.Helper()

	b, err := yaml.Marshal(m.Object)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}

	return path
}

func batchThreeNodeFiles(t *testing.T, g *goldenHost) []string {
	t.Helper()

	fakeISO(t, filepath.Join(g.images, "talos.iso"), "TALOS_V1_14_1")

	dir := t.TempDir()
	cp0 := netMachine(t, "cp0", 50000, ownerNet)
	cp1 := netMachine(t, "cp1", 50001, joinerNet)
	cp2 := netMachine(t, "cp2", 50002, "cidr: 10.254.0.0/24\naddress: 10.254.0.13\n")

	for _, m := range []*unstructured.Unstructured{cp0, cp1, cp2} {
		spec := m.Object["spec"].(map[string]interface{})
		spec["hostForwards"] = append(spec["hostForwards"].([]interface{}), map[string]interface{}{
			"hostPort":  6443 + len(m.GetName()) + int(m.GetName()[2]-'0'),
			"guestPort": 6443,
		})
		delete(m.Object["metadata"].(map[string]interface{}), "uid")
	}

	cp1.Object["spec"].(map[string]interface{})["joins"] = "cp0"
	cp2.Object["spec"].(map[string]interface{})["joins"] = "cp0"

	return []string{
		writeMachineYAML(t, filepath.Join(dir, "cp0.yaml"), cp0),
		writeMachineYAML(t, filepath.Join(dir, "cp1.yaml"), cp1),
		writeMachineYAML(t, filepath.Join(dir, "cp2.yaml"), cp2),
	}
}

func TestWriteMachineRecordIsAtomicAndReadableBySiteMachines(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	dir := filepath.Join(root, "s", "bootstrap-default-cp0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	m := netMachine(t, "cp0", 50000, ownerNet)
	if err := writeMachineRecord(dir, m); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 64)

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if err := writeMachineRecord(dir, m); err != nil {
					errs <- err
					return
				}
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if _, err := siteMachines(root, "s", ""); err != nil {
					errs <- err
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}
}

func TestBringUpManyValidatesBatchBeforeBootingAnyVM(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, g *goldenHost, paths []string) []string
		want   string
	}{
		{
			name: "duplicate machine",
			mutate: func(_ *testing.T, _ *goldenHost, paths []string) []string {
				return []string{paths[0], paths[0]}
			},
			want: "duplicate machine",
		},
		{
			name: "different sites",
			mutate: func(t *testing.T, _ *goldenHost, paths []string) []string {
				m, err := readMachine(paths[1])
				if err != nil {
					t.Fatal(err)
				}
				m.Object["spec"].(map[string]interface{})["site"] = "other"
				writeMachineYAML(t, paths[1], m)
				return paths
			},
			want: "must share a site",
		},
		{
			name: "port collision inside batch",
			mutate: func(t *testing.T, _ *goldenHost, paths []string) []string {
				m, err := readMachine(paths[1])
				if err != nil {
					t.Fatal(err)
				}
				m.Object["spec"].(map[string]interface{})["hostForwards"].([]interface{})[0].(map[string]interface{})["hostPort"] = 50000
				writeMachineYAML(t, paths[1], m)
				return paths
			},
			want: "already forwarded",
		},
		{
			name: "duplicate cluster IP inside batch",
			mutate: func(t *testing.T, _ *goldenHost, paths []string) []string {
				m, err := readMachine(paths[1])
				if err != nil {
					t.Fatal(err)
				}
				m.Object["spec"].(map[string]interface{})["clusterNetwork"].(map[string]interface{})["address"] = "10.254.0.11"
				writeMachineYAML(t, paths[1], m)
				return paths
			},
			want: "both declare 10.254.0.11",
		},
		{
			name: "join cycle",
			mutate: func(t *testing.T, _ *goldenHost, paths []string) []string {
				m, err := readMachine(paths[0])
				if err != nil {
					t.Fatal(err)
				}
				m.Object["spec"].(map[string]interface{})["joins"] = "cp1"
				writeMachineYAML(t, paths[0], m)
				return paths
			},
			want: "spec.joins cycle",
		},
		{
			name: "aggregate memory overcommit",
			mutate: func(_ *testing.T, g *goldenHost, paths []string) []string {
				g.h.memTotal = func() (int, error) { return 4096, nil } // limit 3481 vs 6144 needed
				return paths
			},
			want: "6144 MiB",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newGoldenHost(t, "talos.iso")
			healthyOwner(g.h)
			paths := tc.mutate(t, g, batchThreeNodeFiles(t, g))

			called := false
			err := bringUpMany(context.Background(), g.h, paths, func(context.Context, cluster.UpOptions) error {
				called = true
				return nil
			})
			if err == nil {
				t.Fatalf("bringUpMany succeeded, want error containing %q", tc.want)
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}

			if called {
				t.Error("runner was called after validation failure")
			}
		})
	}
}

func TestBringUpManyRunsOwnerAndJoinersInParallel(t *testing.T) {
	g := newGoldenHost(t, "talos.iso")
	healthyOwner(g.h)

	var probedIPs []string
	var probeMu sync.Mutex
	g.h.probeSegment = func(_ netip.Addr, _ int, target netip.Addr) error {
		probeMu.Lock()
		probedIPs = append(probedIPs, target.String())
		probeMu.Unlock()
		return nil
	}

	// Mark existing owner+joiners as stopped members to ensure restarted batch
	// does not hit awaitingQuorum by clearing in-batch peers from StoppedMembers.
	ownerObj := netMachine(t, "cp0", 50000, ownerNet)
	ownerObj.Object["spec"].(map[string]interface{})["joins"] = ""
	member(t, g.h, ownerObj, false)
	for i, jSpec := range []struct {
		name string
		port int
		net  string
	}{
		{"cp1", 50001, joinerNet},
		{"cp2", 50002, "cidr: 10.254.0.0/24\naddress: 10.254.0.13\n"},
	} {
		_ = i
		jm := netMachine(t, jSpec.name, jSpec.port, jSpec.net)
		jm.Object["spec"].(map[string]interface{})["joins"] = "cp0"
		member(t, g.h, jm, false)
	}

	paths := batchThreeNodeFiles(t, g)

	var startedCount atomic.Int32
	allBooting := make(chan struct{})
	var ownerStopped []string

	err := bringUpMany(context.Background(), g.h, paths, func(ctx context.Context, opts cluster.UpOptions) error {
		if opts.Join == nil {
			ownerStopped = append([]string(nil), opts.StoppedMembers...)
		}

		// Prove all three goroutines start running before owner emits config.
		if startedCount.Add(1) == 3 {
			close(allBooting)
		}

		select {
		case <-allBooting:
		case <-time.After(5 * time.Second):
			return errors.New("siblings did not start concurrently")
		}

		if opts.Join == nil {
			opts.OnConfigured([]byte("shared-secrets"), "https://10.254.0.11:6443")
			time.Sleep(10 * time.Millisecond)
			opts.OnKubeconfig([]byte("shared-kubeconfig"))
			return nil
		}

		sec, ep, err := opts.Join.WaitConfig(ctx)
		if err != nil {
			return err
		}

		if string(sec) != "shared-secrets" || ep != "https://10.254.0.11:6443" {
			return errors.New("unexpected config payload from owner")
		}

		kc, err := opts.Join.WaitKubeconfig(ctx)
		if err != nil {
			return err
		}

		if string(kc) != "shared-kubeconfig" {
			return errors.New("unexpected kubeconfig from owner")
		}

		return nil
	})
	if err != nil {
		t.Fatalf("bringUpMany: %v", err)
	}

	if len(ownerStopped) != 0 {
		t.Errorf("owner StoppedMembers = %v, want empty when joiners are in the same batch", ownerStopped)
	}

	if len(probedIPs) != 2 || probedIPs[0] != "10.254.0.11" || probedIPs[1] != "10.254.0.11" {
		t.Errorf("probed owner IPs = %v, want two probes of 10.254.0.11", probedIPs)
	}
}

func TestBringUpManyOwnerFailureUnblocksJoiners(t *testing.T) {
	g := newGoldenHost(t, "talos.iso")
	healthyOwner(g.h)
	paths := batchThreeNodeFiles(t, g)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := bringUpMany(ctx, g.h, paths, func(runCtx context.Context, opts cluster.UpOptions) error {
		if opts.Join == nil {
			return errors.New("maintenance timed out")
		}

		_, _, wErr := opts.Join.WaitConfig(runCtx)
		return wErr
	})
	if err == nil {
		t.Fatal("expected error when owner failed")
	}

	if !strings.Contains(err.Error(), "cp0: maintenance timed out") {
		t.Errorf("err = %v, want owner failure prioritized", err)
	}
}

func TestLinePrefixWriter(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex

	w := &linePrefixWriter{mu: &mu, w: &buf, prefix: "[node1] "}
	_, _ = w.Write([]byte("line one\npartial "))
	_, _ = w.Write([]byte("end\ntrailing"))
	w.flush()

	want := "[node1] line one\n[node1] partial end\n[node1] trailing\n"
	if buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}
