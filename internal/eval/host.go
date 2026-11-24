package eval

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"github.com/midagedev/toktape/internal/gpu"
	"github.com/midagedev/toktape/internal/procmon"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// collectHost is the host line of the tape: this machine's CPU, memory and
// GPUs when the server runs here, and nothing but the label when it may not.
//
// It is the loopback subset of the recorder's rule (recorder.serverIsLocal also
// recognises this machine's own addresses and hostname): a server reached any
// other way is recorded as a host that is not known, never as this machine. A
// server on this machine reached by its LAN address therefore has no host line
// until the recorder exports that rule.
func collectHost(ctx context.Context, base, fsRoot string, label recorder.HostLabel, gpus gpu.Collector) (tape.HostInfo, []string) {
	var host tape.HostInfo
	if !loopbackBase(base) {
		applyLabel(&host, label)
		return host, []string{fmt.Sprintf("the server answers at %s, which is not this machine's loopback: its CPU, memory and GPUs are not recorded", base)}
	}
	var warns []string
	host, err := procmon.HostInfo(fsRoot)
	if err != nil {
		warns = append(warns, "/proc not readable, CPU, RAM and kernel unknown")
	}
	applyLabel(&host, label)
	if gpus == nil {
		c, ws := gpu.Open(ctx)
		defer c.Close()
		gpus = c
		warns = append(warns, ws...)
	}
	if devices, err := gpus.Devices(ctx); err != nil {
		warns = append(warns, "GPU inventory unreadable, device list empty")
	} else {
		host.GPUs = devices
	}
	return host, warns
}

// applyLabel writes the operator's host label over the name procmon read, and
// marks an observed name as observed.
func applyLabel(h *tape.HostInfo, l recorder.HostLabel) {
	if !l.Set {
		if h.Hostname != "" {
			h.HostnameSource = tape.HostnameObserved
		}
		return
	}
	h.Hostname = l.Text
	h.HostnameSource = tape.HostnameLabelled
}

// loopbackBase reports whether the server URL names this machine's loopback.
func loopbackBase(base string) bool {
	u, err := url.Parse(server.NormalizeBaseURL(base))
	if err != nil {
		return false
	}
	h := u.Hostname()
	if strings.EqualFold(h, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && a.Unmap().IsLoopback()
}
