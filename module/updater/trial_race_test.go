package updater

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConfirmingAndQuittingAtOnceKeepTheNextTrial(t *testing.T) {
	for n := 0; n < 200; n++ {
		dir := t.TempDir()
		target := filepath.Join(dir, "App")
		m := &UpdaterModule{cfg: Config{CurrentVersion: "v2.0.0"}, dataDir: dir}
		m.trial.pending = &trial{From: "v1.0.0", To: "v2.0.0", Target: target}
		m.trial.started = time.Now()
		done := make(chan struct{})
		go func() { m.confirmTrial(); close(done) }()
		m.settleTrial()
		next := trial{From: "v2.0.0", To: "v3.0.0", Target: target}
		m.flow.mu.Lock()
		_ = m.saveTrial(next)
		_ = os.WriteFile(backupOf(target), []byte("2.0.0"), 0o600)
		m.flow.mu.Unlock()
		<-done
		if m.readState(trialFile) == "" {
			t.Fatalf("run %d: the confirmation of 2.0.0 deleted the trial of 3.0.0", n)
		}
		if _, err := os.Stat(backupOf(target)); err != nil {
			t.Fatalf("run %d: the backup kept for 3.0.0 is gone", n)
		}
	}
}
