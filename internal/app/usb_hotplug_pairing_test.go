package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type usbHotplugHarness struct {
	app           *application
	cancel        context.CancelFunc
	plugged       atomic.Bool
	validateCalls atomic.Int32
	pairCalls     atomic.Int32
	infoCalls     atomic.Int32
}

type usbHotplugMockOpts struct {
	udid       string
	plugged    bool
	wifiErr    error
	onValidate func(call int32) ([]byte, error)
	onPair     func(call int32) ([]byte, error)
	deviceName string
	battery    string
}

func newUSBHotplugHarness(t *testing.T, opts usbHotplugMockOpts) *usbHotplugHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := defaultRuntimeConfig()
	cfg.PresenceInterval = 15 * time.Millisecond
	h := &usbHotplugHarness{app: newApplicationWithRuntime(ctx, cfg), cancel: cancel}
	h.app.lockdownDir = t.TempDir()
	h.plugged.Store(opts.plugged)
	h.app.cmdRunner = func(_ context.Context, bin string, args, env []string) ([]byte, error) {
		switch bin {
		case cmdIdeviceID:
			if envHas(env, "USBMUXD_SOCKET_ADDRESS") {
				return nil, opts.wifiErr
			}
			if h.plugged.Load() {
				return []byte(opts.udid + "\n"), nil
			}
		case cmdIdevicePair:
			if argsHas(args, "validate") {
				n := h.validateCalls.Add(1)
				if opts.onValidate != nil {
					return opts.onValidate(n)
				}
				return []byte("SUCCESS: Validated pairing"), nil
			}
			if argsHas(args, "pair") {
				n := h.pairCalls.Add(1)
				if opts.onPair != nil {
					return opts.onPair(n)
				}
				return nil, nil
			}
		case cmdIdeviceInfo:
			h.infoCalls.Add(1)
			if argsHasPair(args, "-k", "DeviceName") && opts.deviceName != "" {
				return []byte(opts.deviceName + "\n"), nil
			}
			if argsHasPair(args, "-k", "BatteryCurrentCapacity") && opts.battery != "" {
				return []byte(opts.battery + "\n"), nil
			}
			if argsHasPair(args, "-k", "ExternalConnected") {
				return []byte("true\n"), nil
			}
			return []byte("85"), nil
		}
		return nil, nil
	}
	return h
}

func (h *usbHotplugHarness) startPoller() func() {
	done := make(chan struct{})
	go func() { defer close(done); h.app.statusPoller(h.app.rootCtx) }()
	return func() { h.cancel(); <-done }
}

func TestUSBHotplugUnpairedDevicePairsOnceWithout30sHandshakeStorm(t *testing.T) {
	const udid = "USB-HOTPLUG-NEW"
	h := newUSBHotplugHarness(t, usbHotplugMockOpts{
		udid: udid,
		onValidate: func(int32) ([]byte, error) {
			return []byte("ERROR: Device " + udid + " is not paired with this host"), errors.New("exit status 1")
		},
		onPair: func(int32) ([]byte, error) {
			return []byte("ERROR: Please accept the trust dialog on the device."), errors.New("exit status 1")
		},
	})
	stop := h.startPoller()
	time.Sleep(30 * time.Millisecond)
	h.plugged.Store(true)

	waitFor(t, func() bool {
		return operationStateForTest(h.app, udid).PairingState == pairingStateWaitingForTrust
	}, 2*time.Second)

	time.Sleep(80 * time.Millisecond)
	h.app.refreshDetails()
	h.app.refreshDetails()
	stop()

	if h.pairCalls.Load() != 1 || h.validateCalls.Load() != 1 || h.infoCalls.Load() != 0 {
		t.Fatalf("unpaired hotplug counts = pair:%d validate:%d info:%d, want 1/1/0",
			h.pairCalls.Load(), h.validateCalls.Load(), h.infoCalls.Load())
	}
}

func TestUSBHotplugLockedDeviceDoesNotCause30sHandshakeStormAndRetriesOnReplug(t *testing.T) {
	const udid = "USB-HOTPLUG-LOCKED"
	var unlocked atomic.Bool
	h := newUSBHotplugHarness(t, usbHotplugMockOpts{
		udid:       udid,
		deviceName: "My iPhone",
		onValidate: func(int32) ([]byte, error) {
			if !unlocked.Load() {
				return []byte("ERROR: Could not validate with device " + udid + " because a passcode is set."), errors.New("exit status 1")
			}
			return []byte("SUCCESS: Validated pairing"), nil
		},
	})
	stop := h.startPoller()
	time.Sleep(25 * time.Millisecond)
	h.plugged.Store(true)

	waitFor(t, func() bool {
		st := operationStateForTest(h.app, udid)
		return st.PairingState == pairingStateFailed && st.PairingErrorCode == "device_locked"
	}, 2*time.Second)

	time.Sleep(80 * time.Millisecond)
	h.app.refreshDetails()
	h.app.refreshDetails()
	if h.validateCalls.Load() != 1 || h.pairCalls.Load() != 0 || h.infoCalls.Load() != 0 {
		t.Fatalf("locked storm counts = validate:%d pair:%d info:%d, want 1/0/0",
			h.validateCalls.Load(), h.pairCalls.Load(), h.infoCalls.Load())
	}

	h.plugged.Store(false)
	waitFor(t, func() bool {
		h.app.mu.RLock()
		defer h.app.mu.RUnlock()
		return h.app.devices[udid] != nil && !h.app.devices[udid].IsOnline
	}, 2*time.Second)

	unlocked.Store(true)
	h.plugged.Store(true)
	waitFor(t, func() bool {
		h.app.mu.RLock()
		defer h.app.mu.RUnlock()
		d := h.app.devices[udid]
		return h.app.deviceOperationStates[udid].PairingState == pairingStatePaired && d != nil && d.Name == "My iPhone"
	}, 2*time.Second)
	stop()

	if h.validateCalls.Load() != 2 || h.infoCalls.Load() == 0 {
		t.Fatalf("after replug: validate=%d info=%d, want 2/>0", h.validateCalls.Load(), h.infoCalls.Load())
	}
}

func TestUSBHotplugAlreadyPairedRecordValidatesAndReadsDetails(t *testing.T) {
	const udid = "USB-HOTPLUG-PAIRED"
	h := newUSBHotplugHarness(t, usbHotplugMockOpts{udid: udid, plugged: true, deviceName: "Paired iPhone", battery: "92"})
	if err := os.WriteFile(filepath.Join(h.app.lockdownDir, udid+".plist"), []byte("<plist/>"), 0600); err != nil {
		t.Fatal(err)
	}
	h.app.mu.Lock()
	for id, d := range h.app.loadPairedDevices() {
		h.app.devices[id] = d
		h.app.deviceOperationStates[id] = deviceOperationState{PairingState: pairingStatePaired}
	}
	h.app.mu.Unlock()

	stop := h.startPoller()
	waitFor(t, func() bool {
		h.app.mu.RLock()
		defer h.app.mu.RUnlock()
		d := h.app.devices[udid]
		return d != nil && d.IsOnline && d.Name == "Paired iPhone" && d.BatteryLevel == 92
	}, 2*time.Second)

	beforeInfo := h.infoCalls.Load()
	h.app.refreshDetails()
	time.Sleep(50 * time.Millisecond)
	stop()

	if h.validateCalls.Load() != 1 || h.pairCalls.Load() != 0 || h.infoCalls.Load() <= beforeInfo {
		t.Fatalf("paired counts = validate:%d pair:%d info:%d (before %d)",
			h.validateCalls.Load(), h.pairCalls.Load(), h.infoCalls.Load(), beforeInfo)
	}
}

func TestLoadPairedDevicesIgnoresDotAndNonPlistTempFiles(t *testing.T) {
	app := newApplication()
	dir := t.TempDir()
	app.lockdownDir = dir
	for name, body := range map[string]string{
		"VALID-UDID-001.plist":             "<plist/>",
		".GHOST-DOT.plist":                 "<plist/>",
		".VALID-UDID-001.plist.tmp.abc123": "<plist/>",
		"VALID-UDID-002.plist.tmp.xyz789":  "<plist/>",
		"EMPTY-UDID.plist":                 "",
		"SystemConfiguration.plist":        "<plist/>",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got := app.loadPairedDevices()
	if len(got) != 1 || got["VALID-UDID-001"] == nil {
		t.Fatalf("loadPairedDevices() = %+v, want only VALID-UDID-001", got)
	}
}

func TestRefreshDevicesAndRecoveryRespectLocalUSBSingleFlight(t *testing.T) {
	t.Run("startup refresh plus pending recovery only pairs once", func(t *testing.T) {
		h := newUSBHotplugHarness(t, usbHotplugMockOpts{
			udid:    "USB-STARTUP-001",
			plugged: true,
			onValidate: func(int32) ([]byte, error) {
				return []byte("ERROR: Device USB-STARTUP-001 is not paired with this host"), errors.New("exit status 1")
			},
			onPair: func(int32) ([]byte, error) {
				return []byte("ERROR: Please accept the trust dialog on the screen of device"), errors.New("exit status 1")
			},
		})
		h.app.connectionUSBProcessStarted(1234)
		if err := h.app.RefreshDevices(); err != nil {
			t.Fatalf("initial RefreshDevices failed: %v", err)
		}
		h.app.refreshRecoveredConnections()
		if h.pairCalls.Load() != 1 || operationStateForTest(h.app, "USB-STARTUP-001").PairingState != pairingStateWaitingForTrust {
			t.Fatalf("pairCalls=%d state=%+v, want 1/waiting_for_trust", h.pairCalls.Load(), operationStateForTest(h.app, "USB-STARTUP-001"))
		}
	})

	t.Run("netmuxd unavailable does not cause 4s USB pairing storm", func(t *testing.T) {
		h := newUSBHotplugHarness(t, usbHotplugMockOpts{
			udid:    "USB-LOCKED-NETDOWN",
			plugged: true,
			wifiErr: errors.New("netmuxd down"),
			onValidate: func(int32) ([]byte, error) {
				return []byte("ERROR: Device USB-LOCKED-NETDOWN is not paired with this host"), errors.New("exit status 1")
			},
			onPair: func(int32) ([]byte, error) {
				return []byte("ERROR: Could not pair because a passcode is set."), errors.New("exit status 1")
			},
		})
		h.app.connectionUSBProcessStarted(4321)
		for i := 0; i < 5; i++ {
			h.app.refreshRecoveredConnections()
		}
		if h.pairCalls.Load() != 1 || h.validateCalls.Load() != 1 || !h.app.connectionRefreshPending {
			t.Fatalf("netmuxd outage ticks: pair=%d validate=%d pending=%v, want 1/1/true",
				h.pairCalls.Load(), h.validateCalls.Load(), h.app.connectionRefreshPending)
		}
	})
}

func TestLocalUSBPairingSelfHealsFromStuckCheckingAndTrustRetry(t *testing.T) {
	t.Run("checking reverts to unknown when transport switches to Wi-Fi mid-validate", func(t *testing.T) {
		app := newApplication()
		dev := &device{UDID: "DUAL-001", IsOnline: true, Connection: connectionTypeDesc(connectTypeUSB)}
		app.devices[dev.UDID] = dev
		app.cmdRunner = func(_ context.Context, bin string, args, _ []string) ([]byte, error) {
			if bin == cmdIdevicePair && argsHas(args, "validate") {
				app.mu.Lock()
				app.devices[dev.UDID].Connection = connectionTypeDesc(connectTypeNetwork)
				app.mu.Unlock()
			}
			return nil, nil
		}
		app.pairDevice(cloneDevice(dev))
		if st := operationStateForTest(app, dev.UDID); st.PairingState != pairingStateUnknown {
			t.Fatalf("rejected publisher must revert checking to unknown, got %+v", st)
		}
	})

	t.Run("trust retry releases connection task during sleep and reverts on epoch change", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		app := newApplicationWithRuntime(ctx, defaultRuntimeConfig())
		dev := &device{UDID: "TRUST-SELFHEAL", IsOnline: true, Connection: connectionTypeDesc(connectTypeUSB)}
		app.devices[dev.UDID] = dev
		app.setPairingState(dev.UDID, pairingStateWaitingForTrust, "trust_required", "wait")
		app.cmdRunner = func(_ context.Context, _ string, _, _ []string) ([]byte, error) {
			return []byte("Please accept the trust dialog"), errors.New("exit status 1")
		}

		done := make(chan struct{})
		go func() { defer close(done); app.retryPairAfterTrustWithSchedule(dev.UDID, 80*time.Millisecond, 3) }()

		waitFor(t, func() bool {
			app.mu.RLock()
			defer app.mu.RUnlock()
			return app.usbTrustRetryInFlight[dev.UDID]
		}, time.Second)
		app.mu.RLock()
		tasksDuringSleep := app.connectionTasks
		app.mu.RUnlock()
		if tasksDuringSleep != 0 {
			t.Fatalf("retryPairAfterTrust must not hold connection task while sleeping, got %d", tasksDuringSleep)
		}

		app.connectionProcessStarted(connectionUSB)
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("retryPairAfterTrust did not exit after epoch change")
		}
		if st := operationStateForTest(app, dev.UDID); st.PairingState != pairingStateUnknown {
			t.Fatalf("waiting_for_trust must revert to unknown on epoch exit, got %+v", st)
		}
	})
}

func TestLocalUSBTransientFailureBoundedValidateRetryAutoRecovers(t *testing.T) {
	t.Run("auto-recovers via validate-only after unlock with zero pair calls", func(t *testing.T) {
		h := newUSBHotplugHarness(t, usbHotplugMockOpts{
			udid: "USB-UNLOCK-001", plugged: true, deviceName: "Unlocked Phone", battery: "85",
			onValidate: func(call int32) ([]byte, error) {
				if call == 1 {
					return []byte("ERROR: Could not validate because a passcode is set."), errors.New("exit status 1")
				}
				return nil, nil
			},
		})
		h.app.usbPairingRetryBackoffs = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond}
		stop := h.startPoller()
		waitFor(t, func() bool {
			return operationStateForTest(h.app, "USB-UNLOCK-001").PairingState == pairingStatePaired
		}, 2*time.Second)
		stop()
		if h.pairCalls.Load() != 0 || h.validateCalls.Load() < 2 || h.infoCalls.Load() == 0 {
			t.Fatalf("auto-recover counts = validate:%d pair:%d info:%d", h.validateCalls.Load(), h.pairCalls.Load(), h.infoCalls.Load())
		}
	})

	t.Run("stops after 3 bounded validate retries when still failing", func(t *testing.T) {
		h := newUSBHotplugHarness(t, usbHotplugMockOpts{
			udid: "USB-STILL-LOCKED", plugged: true,
			onValidate: func(int32) ([]byte, error) {
				return []byte("ERROR: Could not validate because a passcode is set."), errors.New("exit status 1")
			},
		})
		h.app.usbPairingRetryBackoffs = []time.Duration{15 * time.Millisecond, 15 * time.Millisecond, 15 * time.Millisecond}
		stop := h.startPoller()
		waitFor(t, func() bool { return h.validateCalls.Load() == 4 }, 2*time.Second)
		time.Sleep(100 * time.Millisecond)
		stop()
		if h.validateCalls.Load() != 4 || h.pairCalls.Load() != 0 {
			t.Fatalf("bounded retries = validate:%d pair:%d, want 4/0", h.validateCalls.Load(), h.pairCalls.Load())
		}
	})
}

func TestRefreshDetailsDoesNotFreezeWiFiDeviceWhenPairingFailed(t *testing.T) {
	h := newUSBHotplugHarness(t, usbHotplugMockOpts{udid: "WIFI-DETAIL-001", deviceName: "WiFi iPad", battery: "92"})
	h.app.devices["WIFI-DETAIL-001"] = &device{UDID: "WIFI-DETAIL-001", IsOnline: true, Connection: connectionTypeDesc(connectTypeNetwork)}
	h.app.deviceOperationStates["WIFI-DETAIL-001"] = deviceOperationState{PairingState: pairingStateFailed, PairingErrorCode: "device_locked"}
	h.app.refreshDetails()
	h.app.mu.RLock()
	got := cloneDevice(h.app.devices["WIFI-DETAIL-001"])
	h.app.mu.RUnlock()
	if got.BatteryLevel != 92 || !got.IsCharging || got.Name != "WiFi iPad" {
		t.Fatalf("Wi-Fi device details must remain fresh when PairingState=failed, got %+v", got)
	}
}

func TestScheduleLocalUSBPairingSetsCheckingSynchronouslyToBlockDetailsRace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newApplicationWithRuntime(ctx, defaultRuntimeConfig())
	app.devices["USB-RACE-001"] = &device{UDID: "USB-RACE-001", IsOnline: true, Connection: connectionTypeDesc(connectTypeUSB)}
	app.deviceOperationStates["USB-RACE-001"] = deviceOperationState{PairingState: pairingStatePaired}

	gate := make(chan struct{})
	var infoCalls atomic.Int32
	app.cmdRunner = func(_ context.Context, bin string, _, _ []string) ([]byte, error) {
		if bin == cmdIdevicePair {
			<-gate
			return []byte("ERROR: Device USB-RACE-001 is not paired with this host"), errors.New("exit status 1")
		}
		if bin == cmdIdeviceInfo {
			infoCalls.Add(1)
		}
		return nil, nil
	}

	app.scheduleLocalUSBPairing([]string{"USB-RACE-001"})
	if st := operationStateForTest(app, "USB-RACE-001"); st.PairingState != pairingStateChecking {
		t.Fatalf("scheduleLocalUSBPairing must set checking synchronously, got %+v", st)
	}
	app.refreshDetails()
	close(gate)
	waitFor(t, func() bool {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return !app.usbPairingInFlight["USB-RACE-001"]
	}, time.Second)
	if infoCalls.Load() != 0 {
		t.Fatalf("refreshDetails raced ahead of hotplug pairing (%d ideviceinfo calls)", infoCalls.Load())
	}
}
