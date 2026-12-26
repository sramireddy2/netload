// Package core is the Go binding for the C++ rate core.
//
// cgo compiles every *.cpp file in this directory into the package, so the Go
// build needs no separate library step. The CMake project in this directory
// builds the same sources natively for the C++ tests.
package core

/*
#cgo CXXFLAGS: -std=c++17 -Wall -Wextra -fno-exceptions -fno-rtti
#include "netload_core.h"
*/
import "C"

import (
	"errors"
	"math"
	"time"
)

// HeaderABIVersion is the ABI version declared in netload_core.h at the time
// this binding was compiled.
const HeaderABIVersion = uint32(C.NL_CORE_ABI_VERSION)

// ABIVersion reports the ABI version of the compiled C++ core.
func ABIVersion() uint32 {
	return uint32(C.nl_core_abi_version())
}

// WaitForever is the wait Take reports when the bucket's rate is zero.
const WaitForever = time.Duration(math.MaxInt64)

// TokenBucket decides how many bytes may be sent right now. It has no clock:
// every call passes in the current time as nanoseconds on a monotonic clock of
// the caller's choosing. See token_bucket.hpp for the full semantics.
//
// A TokenBucket is not safe for concurrent use, and must be closed.
type TokenBucket struct {
	p *C.nl_bucket
}

// NewTokenBucket returns an empty bucket that refills at rate bytes per second
// and holds at most depth worth of traffic.
func NewTokenBucket(rateBytesPerSec uint64, depth time.Duration, nowNs uint64) (*TokenBucket, error) {
	if depth < 0 {
		depth = 0
	}
	p := C.nl_bucket_new(C.uint64_t(rateBytesPerSec), C.uint64_t(depth), C.uint64_t(nowNs))
	if p == nil {
		return nil, errors.New("core: out of memory")
	}
	return &TokenBucket{p: p}, nil
}

// Take asks to send up to want bytes at time nowNs. It returns the bytes
// granted, in whole multiples of quantum unless want is smaller than one
// quantum. If nothing is granted, wait is how long until the smallest useful
// grant becomes available (WaitForever if the rate is zero).
func (b *TokenBucket) Take(nowNs, want, quantum uint64) (granted uint64, wait time.Duration) {
	var waitNs C.uint64_t
	granted = uint64(C.nl_bucket_take(b.p, C.uint64_t(nowNs), C.uint64_t(want), C.uint64_t(quantum), &waitNs))
	if uint64(waitNs) > uint64(math.MaxInt64) {
		return granted, WaitForever
	}
	return granted, time.Duration(waitNs)
}

// SetRate changes the refill rate, keeping tokens already earned.
func (b *TokenBucket) SetRate(rateBytesPerSec, nowNs uint64) {
	C.nl_bucket_set_rate(b.p, C.uint64_t(rateBytesPerSec), C.uint64_t(nowNs))
}

// SetDepth changes how much traffic, as time at the current rate, the bucket
// may hold.
func (b *TokenBucket) SetDepth(depth time.Duration) {
	C.nl_bucket_set_depth(b.p, C.uint64_t(max(depth, 0)))
}

// Close frees the bucket. It must not be used afterwards.
func (b *TokenBucket) Close() {
	C.nl_bucket_free(b.p)
	b.p = nil
}

// DelayEstimate is a DelayEstimator's view at one moment.
type DelayEstimate struct {
	// HasBaseline is false until the first sample.
	HasBaseline bool
	// HasCurrent is false when no sample arrived within the short window.
	HasCurrent bool
	Baseline   time.Duration
	Current    time.Duration
	// Added is Current minus Baseline, never negative. It is meaningful only
	// when Valid reports true.
	Added   time.Duration
	Samples uint64
}

// Valid reports whether Added is a real measurement.
func (e DelayEstimate) Valid() bool { return e.HasBaseline && e.HasCurrent }

// DelayEstimator turns round-trip times into the delay being added on top of
// the path's baseline. See delay_estimator.hpp for the full semantics.
//
// A DelayEstimator is not safe for concurrent use, and must be closed.
type DelayEstimator struct {
	p *C.nl_delay
}

// NewDelayEstimator returns an estimator whose baseline is the smallest sample
// in baselineWindow and whose current value is the smallest in currentWindow.
// Zero selects the default (60 s and 100 ms).
func NewDelayEstimator(baselineWindow, currentWindow time.Duration) (*DelayEstimator, error) {
	p := C.nl_delay_new(C.uint64_t(max(baselineWindow, 0)), C.uint64_t(max(currentWindow, 0)))
	if p == nil {
		return nil, errors.New("core: out of memory")
	}
	return &DelayEstimator{p: p}, nil
}

// OnSample records one round-trip time measured at nowNs. Zero and negative
// values are ignored.
func (d *DelayEstimator) OnSample(nowNs uint64, rtt time.Duration) {
	if rtt <= 0 {
		return
	}
	C.nl_delay_on_sample(d.p, C.uint64_t(nowNs), C.uint64_t(rtt))
}

// Estimate returns the estimate as of nowNs.
func (d *DelayEstimator) Estimate(nowNs uint64) DelayEstimate {
	var e C.nl_delay_estimate
	C.nl_delay_get(d.p, C.uint64_t(nowNs), &e)
	return DelayEstimate{
		HasBaseline: e.flags&C.NL_DELAY_HAS_BASELINE != 0,
		HasCurrent:  e.flags&C.NL_DELAY_HAS_CURRENT != 0,
		Baseline:    time.Duration(e.baseline_ns),
		Current:     time.Duration(e.current_ns),
		Added:       time.Duration(e.added_ns),
		Samples:     uint64(e.samples),
	}
}

// Rebase starts the baseline afresh from the current round trip. Call it when
// a Controller reports ControlRebase: the path itself has changed, and the old
// baseline describes a path that no longer exists.
func (d *DelayEstimator) Rebase(nowNs uint64) {
	C.nl_delay_rebase(d.p, C.uint64_t(nowNs))
}

// Close frees the estimator. It must not be used afterwards.
func (d *DelayEstimator) Close() {
	C.nl_delay_free(d.p)
	d.p = nil
}

// ControlState says which phase a Controller is in.
type ControlState uint32

const (
	// ControlStartup: the rate doubles every second.
	ControlStartup ControlState = C.NL_CONTROL_STARTUP
	// ControlSteady: the rate returns to, and then tests, the rate at which delay
	// last appeared.
	ControlSteady ControlState = C.NL_CONTROL_STEADY
	// ControlHolding: someone else is filling the queue; the rate is neither
	// cut nor raised. Not with ControlConfig.YieldWhenCrowded.
	ControlHolding ControlState = C.NL_CONTROL_HOLDING
)

func (s ControlState) String() string {
	switch s {
	case ControlStartup:
		return "startup"
	case ControlHolding:
		return "holding"
	}
	return "steady"
}

// ControlEvent says what one Tick did to the rate, beyond the usual climb.
type ControlEvent uint32

const (
	ControlNone ControlEvent = C.NL_CONTROL_EVENT_NONE
	// ControlCutDelay: cut because the added delay was over the threshold.
	ControlCutDelay ControlEvent = C.NL_CONTROL_EVENT_CUT_DELAY
	// ControlCutLoss: cut because packets were being lost.
	ControlCutLoss ControlEvent = C.NL_CONTROL_EVENT_CUT_LOSS
	// ControlBackoff: cut because there had been no measurement for too long.
	ControlBackoff ControlEvent = C.NL_CONTROL_EVENT_BACKOFF
	// ControlRebase: not a cut. The path itself got longer; the caller must
	// call Rebase on the estimators feeding the controller before its next
	// Tick.
	ControlRebase ControlEvent = C.NL_CONTROL_EVENT_REBASE
)

// IsCut reports whether the event lowered the rate.
func (e ControlEvent) IsCut() bool {
	return e == ControlCutDelay || e == ControlCutLoss || e == ControlBackoff
}

func (e ControlEvent) String() string {
	switch e {
	case ControlCutDelay:
		return "cut_delay"
	case ControlCutLoss:
		return "cut_loss"
	case ControlBackoff:
		return "backoff"
	case ControlRebase:
		return "rebase"
	}
	return ""
}

// ControlConfig sets up a Controller. Rates are bytes per second. A zero in
// any field selects its default.
type ControlConfig struct {
	// Budget is the delay the user tolerates being added (15 ms).
	Budget time.Duration
	// StartRate is the rate the transfer starts at (1 Mbit/s).
	StartRate uint64
	// MinRate is the floor (100 kbit/s).
	MinRate uint64
	// MaxRate is the ceiling; zero means none.
	MaxRate uint64
	// YieldWhenCrowded chooses what happens while someone else keeps the queue
	// full: false holds the rate once cuts have stopped helping, true keeps
	// cutting (yield).
	YieldWhenCrowded bool
}

// ControlInput is what a Controller is told at each tick.
type ControlInput struct {
	// HasDelay says Added is a measurement.
	HasDelay bool
	Added    time.Duration
	// HasRates says the three fields below are set: bytes per second handed
	// to the network and acknowledged over the last RateWindow.
	HasRates      bool
	SentRate      uint64
	DeliveredRate uint64
	RateWindow    time.Duration
	// Loss says packets are being lost.
	Loss bool
	// BaseRTT is the path's round trip with an empty queue; zero if unknown.
	BaseRTT time.Duration
	// Packet is how long one full packet takes at the rate being sent; zero
	// if unknown.
	Packet time.Duration
}

// ControlOutput is a Controller's decision.
type ControlOutput struct {
	// Rate is the rate to send at from now on, in bytes per second.
	Rate uint64
	// Threshold is the added delay above which the rate is cut.
	Threshold time.Duration
	State     ControlState
	Event     ControlEvent
	// Limited: the rate would have climbed, but the sender is not using what
	// it is already allowed.
	Limited bool
	// Frozen: the rate would have climbed, but there is no recent delay
	// measurement.
	Frozen bool
}

// Controller turns the measured added delay into the rate to send at. See
// rate_controller.hpp for the full semantics.
//
// A Controller is not safe for concurrent use, and must be closed.
type Controller struct {
	p *C.nl_control
}

// NewController returns a controller at its start rate.
func NewController(cfg ControlConfig) (*Controller, error) {
	c := C.nl_control_config{
		budget_ns:  C.uint64_t(max(cfg.Budget, 0)),
		start_rate: C.uint64_t(cfg.StartRate),
		min_rate:   C.uint64_t(cfg.MinRate),
		max_rate:   C.uint64_t(cfg.MaxRate),
	}
	if cfg.YieldWhenCrowded {
		c.flags |= C.NL_CONTROL_CFG_YIELD_WHEN_CROWDED
	}
	p := C.nl_control_new(&c)
	if p == nil {
		return nil, errors.New("core: out of memory")
	}
	return &Controller{p: p}, nil
}

// Rate returns the rate currently in force, in bytes per second.
func (c *Controller) Rate() uint64 {
	return uint64(C.nl_control_rate(c.p))
}

// Tick advances the controller to nowNs with the latest measurements and
// returns its decision. Call it at a steady interval.
func (c *Controller) Tick(nowNs uint64, in ControlInput) ControlOutput {
	ci := C.nl_control_input{
		added_ns:       C.uint64_t(max(in.Added, 0)),
		sent_rate:      C.uint64_t(in.SentRate),
		delivered_rate: C.uint64_t(in.DeliveredRate),
		rate_window_ns: C.uint64_t(max(in.RateWindow, 0)),
		base_rtt_ns:    C.uint64_t(max(in.BaseRTT, 0)),
		packet_ns:      C.uint64_t(max(in.Packet, 0)),
	}
	if in.HasDelay {
		ci.flags |= C.NL_CONTROL_IN_HAS_DELAY
	}
	if in.HasRates {
		ci.flags |= C.NL_CONTROL_IN_HAS_RATES
	}
	if in.Loss {
		ci.flags |= C.NL_CONTROL_IN_LOSS
	}
	var co C.nl_control_output
	C.nl_control_tick(c.p, C.uint64_t(nowNs), &ci, &co)
	return ControlOutput{
		Rate:      uint64(co.rate),
		Threshold: time.Duration(co.threshold_ns),
		State:     ControlState(co.state),
		Event:     ControlEvent(co.event),
		Limited:   co.flags&C.NL_CONTROL_OUT_LIMITED != 0,
		Frozen:    co.flags&C.NL_CONTROL_OUT_FROZEN != 0,
	}
}

// Close frees the controller. It must not be used afterwards.
func (c *Controller) Close() {
	C.nl_control_free(c.p)
	c.p = nil
}
