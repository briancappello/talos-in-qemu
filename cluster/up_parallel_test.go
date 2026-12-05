package cluster

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestUpLazyJoinHooksOverlapInstallWithOwner(t *testing.T) {
	t.Parallel()

	owner := newFixture(t)
	owner.opts.ClusterNetwork = testClusterNetwork()
	owner.opts.hooks.kubeconfig = func(_ context.Context, talosconfig []byte, endpoint string) ([]byte, error) {
		if err := owner.rec.at("kubeconfig", endpoint, talosconfig); err != nil {
			return nil, err
		}

		return kubeconfigFor(t, "https://10.254.0.11:6443"), nil
	}

	var (
		cfgOnce sync.Once
		kcOnce  sync.Once
		cfgCh   = make(chan struct{})
		kcCh    = make(chan []byte, 1)
		gotEp   string
		gotSec  []byte
	)

	owner.opts.OnConfigured = func(secrets []byte, endpoint string) {
		cfgOnce.Do(func() {
			gotSec = append([]byte(nil), secrets...)
			gotEp = endpoint
			close(cfgCh)
		})
	}
	owner.opts.OnKubeconfig = func(kc []byte) {
		kcOnce.Do(func() {
			kcCh <- append([]byte(nil), kc...)
			close(kcCh)
		})
	}

	joinerApplied := make(chan struct{})
	baseOwnerWait := owner.opts.hooks.waitBootstrapReady
	owner.opts.hooks.waitBootstrapReady = func(ctx context.Context, tc []byte, ep string, to time.Duration) error {
		// Prove the joiner reaches applyConfig BEFORE owner finishes install+reboot.
		select {
		case <-joinerApplied:
		case <-time.After(5 * time.Second):
			t.Error("joiner did not reach applyConfig while owner was still installing")
		}

		return baseOwnerWait(ctx, tc, ep, to)
	}

	joiner := newFixture(t)
	joiner.opts.ClusterName = "joiner"
	joiner.opts.TalosEndpoint = "127.0.0.1:50001"
	joiner.opts.KubeEndpoint = "https://127.0.0.1:6444"
	joiner.opts.ClusterNetwork = &ClusterNetwork{
		Address:            netip.MustParsePrefix("10.254.0.12/24"),
		HardwareAddr:       "52:54:00:27:92:96",
		EgressHardwareAddr: "52:54:00:0e:0e:0f",
	}
	baseJoinerApply := joiner.opts.hooks.applyConfig
	joiner.opts.hooks.applyConfig = func(ctx context.Context, ep string, cfg []byte) error {
		if err := baseJoinerApply(ctx, ep, cfg); err != nil {
			return err
		}

		close(joinerApplied)
		return nil
	}

	var gotJoinerKubeconfig []byte
	joiner.opts.hooks.waitNodeReadyAt = func(_ context.Context, kc []byte, addr string, _ time.Duration) error {
		gotJoinerKubeconfig = append([]byte(nil), kc...)
		return joiner.rec.at("waitNodeReadyAt", addr, kc)
	}

	joiner.opts.Join = &JoinOptions{
		WaitConfig: func(ctx context.Context) ([]byte, string, error) {
			select {
			case <-cfgCh:
				return gotSec, gotEp, nil
			case <-ctx.Done():
				return nil, "", ctx.Err()
			}
		},
		WaitKubeconfig: func(ctx context.Context) ([]byte, error) {
			select {
			case kc := <-kcCh:
				return kc, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var ownerErr, joinerErr error

	wg.Add(2)
	go func() {
		defer wg.Done()
		ownerErr = Up(ctx, owner.opts)
	}()
	go func() {
		defer wg.Done()
		joinerErr = Up(ctx, joiner.opts)
	}()
	wg.Wait()

	if ownerErr != nil {
		t.Fatalf("owner Up: %s", redactErr(ownerErr))
	}

	if joinerErr != nil {
		t.Fatalf("joiner Up: %s", redactErr(joinerErr))
	}

	if string(joiner.rec.input.SecretsBundle) != fakeSecrets {
		t.Error("joiner did not receive owner's secrets bundle via WaitConfig")
	}

	if joiner.rec.input.Endpoint != "https://10.254.0.11:6443" {
		t.Errorf("joiner endpoint = %q, want https://10.254.0.11:6443", joiner.rec.input.Endpoint)
	}

	srv, err := EndpointFromKubeconfig(gotJoinerKubeconfig)
	if err != nil {
		t.Fatal(err)
	}

	if srv != "https://127.0.0.1:6443" {
		t.Errorf("joiner kubeconfig server = %q, want owner's forward https://127.0.0.1:6443", srv)
	}
}

func TestUpResumedOwnerEmitsOnConfiguredAndOnKubeconfig(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.opts.ClusterNetwork = testClusterNetwork()
	f.opts.hooks.kubeconfig = func(_ context.Context, talosconfig []byte, endpoint string) ([]byte, error) {
		return kubeconfigFor(t, "https://10.254.0.11:6443"), nil
	}

	for name, data := range map[string]string{
		"talosconfig":             existingTalosconfig,
		"secrets.yaml":            fakeSecrets,
		ClusterEndpointArtifact:   "https://10.254.0.11:6443\n",
	} {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var cfgSecrets, cfgEp string
	var gotKC []byte

	f.opts.OnConfigured = func(secrets []byte, endpoint string) {
		cfgSecrets = string(secrets)
		cfgEp = endpoint
	}
	f.opts.OnKubeconfig = func(kc []byte) {
		gotKC = kc
	}

	f.mustRun(t)

	if cfgSecrets != fakeSecrets {
		t.Error("OnConfigured did not emit secrets.yaml on resume")
	}

	if cfgEp != "https://10.254.0.11:6443" {
		t.Errorf("OnConfigured endpoint = %q, want https://10.254.0.11:6443", cfgEp)
	}

	if len(gotKC) == 0 {
		t.Error("OnKubeconfig did not fire on resume")
	}
}
