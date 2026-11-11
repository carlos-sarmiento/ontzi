package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"time"

	"github.com/carlos-sarmiento/ontzi/internal/config"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// operatorCommand runs "status" or "events" against the state database,
// read-only and alongside the running service (WAL, busy timeout).
func operatorCommand(ctx context.Context, name string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("ontzi "+name, flag.ContinueOnError)
	configPath := fs.String("config", "", "path of the configuration file")
	container := fs.String("container", "", "events: only this container")
	session := fs.String("session", "", "events: only this session")
	since := fs.Duration("since", 0, "events: only the last duration (for example 24h)")
	limit := fs.Int("limit", 200, "events: at most this many, newest kept")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *configPath == "" {
		return fmt.Errorf("-config is required")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state", "ontzi.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	switch name {
	case "status":
		sum, err := st.Summarize(ctx, cfg.Limits.VMBaseMiB)
		if err != nil {
			return err
		}
		return writeStatus(out, sum, cfg.Limits.MemoryPoolGiB, cfg.Limits.BackupPoolGiB)
	default:
		f := store.EventFilter{ContainerID: *container, SessionID: *session, Limit: *limit}
		if *since > 0 {
			f.Since = time.Now().Add(-*since)
		}
		evs, err := st.QueryEvents(ctx, f)
		if err != nil {
			return err
		}
		enc := json.NewEncoder(out)
		for _, e := range evs {
			if err := enc.Encode(map[string]any{"at": e.At.UTC().Format(time.RFC3339), "session": e.SessionID, "agent": e.Agent,
				"container": e.ContainerID, "kind": e.Kind, "detail": e.Detail}); err != nil {
				return err
			}
		}
		return nil
	}
}

func writeStatus(out io.Writer, sum store.Summary, poolGiB, backupGiB int) error {
	states := make([]string, 0, len(sum.ByState))
	for s := range sum.ByState {
		states = append(states, s)
	}
	sort.Strings(states)
	fmt.Fprintf(out, "containers:")
	if len(states) == 0 {
		fmt.Fprintf(out, " none")
	}
	for _, s := range states {
		fmt.Fprintf(out, " %s=%d", s, sum.ByState[s])
	}
	fmt.Fprintf(out, "\nsessions with live containers: %d\n", sum.Sessions)
	pool := int64(poolGiB) * 1024
	pct := 0.0
	if pool > 0 {
		pct = 100 * float64(sum.AllocatedMiB) / float64(pool)
	}
	fmt.Fprintf(out, "memory pool: %d of %d MiB allocated (%.0f%%)\n", sum.AllocatedMiB, pool, pct)
	_, err := fmt.Fprintf(out, "backups: %d available, %.1f of %d GiB\n", sum.BackupsAvailable, float64(sum.BackupBytes)/(1<<30), backupGiB)
	return err
}
