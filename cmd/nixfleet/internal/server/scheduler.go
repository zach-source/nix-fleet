package server

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/nixfleet/nixfleet/internal/inventory"
	"github.com/nixfleet/nixfleet/internal/osupdate"
	"github.com/nixfleet/nixfleet/internal/ssh"
	"github.com/nixfleet/nixfleet/internal/state"
)

// Scheduler runs periodic background tasks
type Scheduler struct {
	server *Server
	stop   chan struct{}
	mu     sync.Mutex
	wg     sync.WaitGroup
	cancel context.CancelFunc
	closed bool
}

// NewScheduler creates a new scheduler
func NewScheduler(server *Server) *Scheduler {
	return &Scheduler{
		server: server,
		stop:   make(chan struct{}),
	}
}

// Start begins the scheduler goroutines
func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.cancel != nil {
		return
	}
	ctx, s.cancel = context.WithCancel(ctx)
	// Drift check scheduler
	if s.server.config.DriftCheckInterval > 0 {
		s.wg.Add(1)
		go s.runPeriodic(ctx, "drift-check", s.server.config.DriftCheckInterval, s.runDriftCheck)
	}

	// Update check scheduler
	if s.server.config.UpdateCheckInterval > 0 {
		s.wg.Add(1)
		go s.runPeriodic(ctx, "update-check", s.server.config.UpdateCheckInterval, s.runUpdateCheck)
	}

	// Health check scheduler
	if s.server.config.HealthCheckInterval > 0 {
		s.wg.Add(1)
		go s.runPeriodic(ctx, "health-check", s.server.config.HealthCheckInterval, s.runHealthCheck)
	}
}

// Stop halts the scheduler
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.stop)
		if s.cancel != nil {
			s.cancel()
		}
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// runPeriodic runs a task at regular intervals
func (s *Scheduler) runPeriodic(ctx context.Context, name string, interval time.Duration, task func(context.Context)) {
	defer s.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	log.Printf("Scheduler: %s enabled (every %s)", name, interval)

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-ticker.C:
			log.Printf("Scheduler: running %s", name)
			task(ctx)
		}
	}
}

// runDriftCheck performs drift detection on all hosts
func (s *Scheduler) runDriftCheck(ctx context.Context) {
	hosts := s.server.inventory.AllHosts()

	totalDrift := 0
	for _, host := range hosts {
		client, err := s.server.pool.GetWithUser(ctx, host.Addr, host.SSHPort, host.SSHUser)
		if err != nil {
			log.Printf("Scheduler: drift check %s - connection failed: %v", host.Name, err)
			continue
		}

		hostState, err := s.server.stateMgr.ReadState(ctx, client)
		if err != nil || len(hostState.ManagedFiles) == 0 {
			continue
		}

		results, err := s.server.stateMgr.CheckDrift(ctx, client, hostState.ManagedFiles)
		if err != nil {
			log.Printf("Scheduler: drift check %s - check failed: %v", host.Name, err)
			continue
		}

		driftCount := 0
		driftFiles := []string{}
		for _, r := range results {
			if r.HasDrift() {
				driftCount++
				driftFiles = append(driftFiles, r.Path)
			}
		}

		// Update state
		hostState.DriftDetected = driftCount > 0
		hostState.DriftFiles = driftFiles
		hostState.LastDriftCheck = time.Now()
		s.server.stateMgr.WriteState(ctx, client, hostState)

		if driftCount > 0 {
			log.Printf("Scheduler: drift check %s - %d file(s) drifted", host.Name, driftCount)
			totalDrift += driftCount
		}
	}

	// Send webhook if drift detected
	if totalDrift > 0 {
		s.server.sendWebhook("drift", map[string]any{
			"source":      "scheduled",
			"total_drift": totalDrift,
			"hosts":       len(hosts),
		})
	}
}

type schedulerExecer interface {
	Exec(ctx context.Context, cmd string) (*ssh.ExecResult, error)
	ExecSudo(ctx context.Context, cmd string) (*ssh.ExecResult, error)
}

// runUpdateCheck checks for pending OS updates
func (s *Scheduler) runUpdateCheck(ctx context.Context) {
	hosts := s.server.inventory.AllHosts()

	totalUpdates := 0
	totalSecurity := 0

	for _, host := range hosts {
		// Only check hosts whose OS updates are driven by NixFleet (Ubuntu APT
		// and Kairos OCI). NixOS updates via Nix flakes, and DGX updates belong
		// to NVIDIA tooling.
		if !host.SupportsOSUpdates() || host.Base == inventory.BaseNixOS {
			continue
		}

		client, err := s.server.pool.GetWithUser(ctx, host.Addr, host.SSHPort, host.SSHUser)
		if err != nil {
			log.Printf("Scheduler: update check %s - connection failed: %v", host.Name, err)
			continue
		}

		pending, security, err := s.checkHostUpdates(ctx, host, client)
		if err != nil {
			log.Printf("Scheduler: update check %s - failed: %v", host.Name, err)
			continue
		}

		totalUpdates += pending
		totalSecurity += security
	}

	if totalUpdates > 0 {
		log.Printf("Scheduler: update check found %d pending updates (%d security)", totalUpdates, totalSecurity)
	}
}

func (s *Scheduler) checkHostUpdates(ctx context.Context, host *inventory.Host, client schedulerExecer) (pending int, security int, err error) {
	driver, err := osupdate.DriverForBase(host.Base)
	if err != nil {
		return 0, 0, err
	}

	if host.Base == inventory.BaseNixOS {
		return 0, 0, nil
	}

	opts := osupdate.CheckOptions{
		TargetImage: host.OSUpdate.KairosImage,
		Registry:    host.OSUpdate.KairosRegistry,
	}
	res, err := driver.CheckPendingUpdates(ctx, client, opts)
	if err != nil {
		return 0, 0, err
	}

	pending = res.TotalCount
	security = len(res.SecurityUpdates)

	hostState, _ := s.server.stateMgr.ReadState(ctx, client)
	if hostState != nil {
		hostState.PendingUpdates = pending
		hostState.SecurityUpdates = security
		hostState.LastUpdateCheck = time.Now()
		if kd, ok := driver.(*osupdate.KairosDriver); ok {
			if rebootReq, rerr := kd.IsRebootRequired(ctx, client); rerr == nil {
				hostState.RebootRequired = rebootReq
				if !rebootReq && hostState.Kairos != nil && (hostState.Kairos.StagedImage != "" || hostState.Kairos.StagedDigest != "") {
					hostState.Kairos.StagedImage = ""
					hostState.Kairos.StagedDigest = ""
					hostState.Kairos.StagedBootID = ""
					hostState.Kairos.StagedAt = time.Time{}
				}
			}
			if kst, kerr := kd.GetState(ctx, client); kerr == nil && kst != nil {
				if hostState.Kairos == nil {
					hostState.Kairos = &state.KairosState{}
				}
				hostState.Kairos.BootMode = kst.BootMode
				hostState.Kairos.Version = kst.Kairos.Version
				hostState.Kairos.Flavor = kst.Kairos.Flavor
				if kst.Kairos.Image != "" {
					if hostState.Kairos.BootedImage != kst.Kairos.Image {
						hostState.Kairos.BootedDigest = ""
					}
					hostState.Kairos.BootedImage = kst.Kairos.Image
					if _, digest, verr := osupdate.ValidateKairosImageRef(kst.Kairos.Image, true); verr == nil && digest != "" {
						hostState.Kairos.BootedDigest = digest
					}
				}
			}
		}
		_ = s.server.stateMgr.WriteState(ctx, client, hostState)
	}

	return pending, security, nil
}

// runHealthCheck checks host connectivity and service health
func (s *Scheduler) runHealthCheck(ctx context.Context) {
	hosts := s.server.inventory.AllHosts()

	online := 0
	offline := 0
	unhealthy := 0

	for _, host := range hosts {
		client, err := s.server.pool.GetWithUser(ctx, host.Addr, host.SSHPort, host.SSHUser)
		if err != nil {
			offline++
			log.Printf("Scheduler: health check %s - offline: %v", host.Name, err)
			continue
		}

		online++

		// Check system status
		result, err := client.Exec(ctx, "systemctl is-system-running 2>/dev/null || echo unknown")
		if err != nil {
			continue
		}

		status := result.Stdout
		if status != "running\n" && status != "degraded\n" {
			unhealthy++
			log.Printf("Scheduler: health check %s - status: %s", host.Name, status)
		}

		// Check reboot required
		reboot, _ := s.server.deployer.CheckRebootNeeded(ctx, client, host.Base)
		if reboot {
			hostState, _ := s.server.stateMgr.ReadState(ctx, client)
			if hostState != nil {
				hostState.RebootRequired = true
				s.server.stateMgr.WriteState(ctx, client, hostState)
			}
		}
	}

	log.Printf("Scheduler: health check - %d online, %d offline, %d unhealthy", online, offline, unhealthy)

	// Send webhook if hosts are offline or unhealthy
	if offline > 0 || unhealthy > 0 {
		s.server.sendWebhook("health", map[string]any{
			"source":    "scheduled",
			"online":    online,
			"offline":   offline,
			"unhealthy": unhealthy,
		})
	}
}
