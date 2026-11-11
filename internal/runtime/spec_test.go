package runtime

import (
	"context"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// The hop key's authorized_keys is mounted read-only where the guest's sshd
// reads it for GuestUser, outside root's home (D-03).
func TestSpecMountsHopKeyForGuestUser(t *testing.T) {
	spec := VMSpec{VMID: "ctr_x-1", AuthorizedKeys: "/h/authorized_keys", HostKey: "/h/host", ResolvConf: "/h/resolv",
		LoopDevice: "/dev/null", NetNSPath: "/run/netns/x", MemoryGiB: 1, CPUs: 1}
	s := &specs.Spec{Linux: &specs.Linux{Resources: &specs.LinuxResources{}}, Process: &specs.Process{}}
	// The first option, WithImageConfig, needs an image; apply the rest.
	for _, o := range SpecOpts(spec, nil)[1:] {
		if err := o(context.Background(), nil, &containers.Container{}, s); err != nil {
			t.Fatal(err)
		}
	}
	found := false
	for _, m := range s.Mounts {
		if m.Source != spec.AuthorizedKeys {
			continue
		}
		found = true
		if m.Destination != GuestAuthorizedKeys {
			t.Errorf("hop key mounted at %s, want %s", m.Destination, GuestAuthorizedKeys)
		}
		ro := false
		for _, opt := range m.Options {
			ro = ro || opt == "ro"
		}
		if !ro {
			t.Errorf("hop key mount %v is not read-only", m.Options)
		}
	}
	if !found {
		t.Fatal("no hop key mount")
	}
	if GuestUser == "root" {
		t.Fatal("guest login is root")
	}
}

// containerd's default spec sets no_new_privs; GuestUser's sudo needs it off.
func TestSpecAllowsSudo(t *testing.T) {
	spec := VMSpec{VMID: "ctr_x-1", LoopDevice: "/dev/null", NetNSPath: "/run/netns/x", MemoryGiB: 1, CPUs: 1}
	ctx := namespaces.WithNamespace(context.Background(), "ontzi")
	s, err := oci.GenerateSpec(ctx, nil, &containers.Container{ID: spec.VMID})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Process.NoNewPrivileges {
		t.Fatal("containerd default no longer sets no_new_privs; revisit withNewPrivileges")
	}
	for _, o := range SpecOpts(spec, nil)[1:] {
		if err := o(ctx, nil, &containers.Container{}, s); err != nil {
			t.Fatal(err)
		}
	}
	if s.Process.NoNewPrivileges {
		t.Fatal("no_new_privs is set; sudo cannot gain root in the guest")
	}
}
