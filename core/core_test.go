package core

import (
	"testing"
	"time"
)

// The binding and the compiled core must agree on the ABI. A mismatch means
// the header changed without the C++ sources being rebuilt (or vice versa).
func TestABIVersionMatchesHeader(t *testing.T) {
	got := ABIVersion()
	if got != HeaderABIVersion {
		t.Fatalf("compiled core reports ABI %d, header declares %d", got, HeaderABIVersion)
	}
	if got < 1 {
		t.Fatalf("ABI version must be at least 1, got %d", got)
	}
}

// The C++ tests cover the bucket's behaviour in depth; this checks that the
// values survive the trip through cgo.
func TestTokenBucketBinding(t *testing.T) {
	const ms = uint64(time.Millisecond)
	b, err := NewTokenBucket(1_000_000, 5*time.Millisecond, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	if got, wait := b.Take(0, 4000, 1000); got != 0 || wait != time.Millisecond {
		t.Fatalf("empty bucket: got %d bytes, wait %v; want 0 bytes, wait 1ms", got, wait)
	}
	if got, wait := b.Take(3*ms, 4000, 1000); got != 3000 || wait != 0 {
		t.Fatalf("after 3 ms: got %d bytes, wait %v; want 3000 bytes, no wait", got, wait)
	}

	b.SetRate(0, 3*ms)
	if got, wait := b.Take(4*ms, 4000, 1000); got != 0 || wait != WaitForever {
		t.Fatalf("zero rate: got %d bytes, wait %v; want 0 bytes, WaitForever", got, wait)
	}
}

// The C++ tests cover the estimator in depth; this checks the binding.
func TestDelayEstimatorBinding(t *testing.T) {
	const ms = uint64(time.Millisecond)
	d, err := NewDelayEstimator(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if e := d.Estimate(0); e.Valid() || e.HasBaseline || e.Samples != 0 {
		t.Fatalf("new estimator: %+v, want nothing measured", e)
	}
	d.OnSample(0, 0) // "no measurement": ignored
	d.OnSample(10*ms, 20*time.Millisecond)
	d.OnSample(500*ms, 35*time.Millisecond)
	e := d.Estimate(500 * ms)
	if !e.Valid() || e.Baseline != 20*time.Millisecond || e.Current != 35*time.Millisecond ||
		e.Added != 15*time.Millisecond || e.Samples != 2 {
		t.Fatalf("after two samples: %+v, want baseline 20ms, current 35ms, added 15ms", e)
	}
	// Half a second with no samples: the baseline stays, the current value goes.
	e = d.Estimate(1000 * ms)
	if e.Valid() || !e.HasBaseline || e.Baseline != 20*time.Millisecond {
		t.Fatalf("after a silence: %+v, want a baseline of 20ms and no current value", e)
	}
}

// The C++ tests cover the controller in depth; this checks the binding.
func TestControllerBinding(t *testing.T) {
	const ms = uint64(time.Millisecond)
	c, err := NewController(ControlConfig{MaxRate: 500_000})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if got := c.Rate(); got != 125_000 {
		t.Fatalf("start rate %d, want 125000 (1 Mbit/s)", got)
	}
	calm := ControlInput{HasDelay: true, Added: time.Millisecond}
	var out ControlOutput
	for now := uint64(0); now <= 1000*ms; now += 20 * ms {
		out = c.Tick(now, calm)
	}
	if out.Rate < 249_000 || out.Rate > 251_000 || out.State != ControlStartup ||
		out.Event != ControlNone || out.Threshold != 10*time.Millisecond {
		t.Fatalf("after 1 s of startup: %+v, want about 250000 bytes/s, startup, threshold 10ms", out)
	}
	for now := 1020 * ms; now <= 5000*ms; now += 20 * ms {
		out = c.Tick(now, calm)
	}
	if out.Rate != 500_000 {
		t.Fatalf("rate %d, want the ceiling of 500000", out.Rate)
	}

	out = c.Tick(5020*ms, ControlInput{HasDelay: true, Added: 30 * time.Millisecond,
		HasRates: true, SentRate: 500_000, DeliveredRate: 400_000, RateWindow: 200 * time.Millisecond})
	if out.Event != ControlCutDelay || out.State != ControlSteady || out.Rate != 340_000 {
		t.Fatalf("over the threshold: %+v, want a cut to 85%% of the 400000 delivered", out)
	}
	if out.Event.String() != "cut_delay" || out.State.String() != "steady" {
		t.Fatalf("names: %q, %q", out.Event, out.State)
	}

	out = c.Tick(6000*ms, ControlInput{Loss: true})
	if out.Event != ControlCutLoss {
		t.Fatalf("loss: %+v, want a cut", out)
	}
	out = c.Tick(7000*ms, ControlInput{HasDelay: true, Added: time.Millisecond,
		HasRates: true, SentRate: 1000, RateWindow: 200 * time.Millisecond})
	if !out.Limited || out.Frozen {
		t.Fatalf("sender far behind: %+v, want Limited", out)
	}
}

func TestControllerHoldAndRebaseBinding(t *testing.T) {
	const ms = uint64(time.Millisecond)
	c, err := NewController(ControlConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// A delay that will not move however often the rate is cut: three cuts,
	// then holding, then (after three seconds of it) a path change.
	still := ControlInput{HasDelay: true, Added: 35 * time.Millisecond, BaseRTT: 20 * time.Millisecond}
	cuts, held := 0, false
	var out ControlOutput
	for now := uint64(0); now < 5000*ms; now += 20 * ms {
		out = c.Tick(now, still)
		if out.Event == ControlRebase {
			break
		}
		if out.Event.IsCut() {
			cuts++
		}
		held = held || out.State == ControlHolding
	}
	if out.Event != ControlRebase || out.Event.IsCut() || cuts != 3 || !held || out.State != ControlStartup {
		t.Fatalf("still delay: %+v after %d cuts (held %v); want 3 cuts, holding, then a rebase", out, cuts, held)
	}
	if out.Event.String() != "rebase" || ControlHolding.String() != "holding" {
		t.Fatalf("names: %q, %q", out.Event, ControlHolding)
	}

	// The path's round trip stretches the wait between cuts: 400 ms + 3 x 300 ms.
	far, err := NewController(ControlConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer far.Close()
	long := ControlInput{HasDelay: true, Added: 40 * time.Millisecond, BaseRTT: 300 * time.Millisecond}
	var at []uint64
	for now := uint64(0); now < 2000*ms; now += 20 * ms {
		if far.Tick(now, long).Event == ControlCutDelay {
			at = append(at, now/ms)
		}
	}
	if len(at) != 2 || at[1]-at[0] != 1300 {
		t.Fatalf("cuts at %v ms on a 300 ms path, want two, 1300 ms apart", at)
	}
}

func TestDelayEstimatorRebase(t *testing.T) {
	const ms = uint64(time.Millisecond)
	d, err := NewDelayEstimator(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.OnSample(0, 20*time.Millisecond)
	d.OnSample(1000*ms, 50*time.Millisecond)
	if e := d.Estimate(1000 * ms); e.Added != 30*time.Millisecond {
		t.Fatalf("before: %+v, want 30 ms added", e)
	}
	d.Rebase(1000 * ms)
	if e := d.Estimate(1000 * ms); !e.Valid() || e.Baseline != 50*time.Millisecond || e.Added != 0 {
		t.Fatalf("after rebase: %+v, want a 50 ms baseline and nothing added", e)
	}
}

func TestTokenBucketSetDepth(t *testing.T) {
	const ms = uint64(time.Millisecond)
	b, err := NewTokenBucket(1_000_000, 5*time.Millisecond, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.SetDepth(20 * time.Millisecond)
	if got, _ := b.Take(1000*ms, 1<<20, 1000); got != 20_000 {
		t.Fatalf("after deepening to 20 ms: got %d bytes, want 20000", got)
	}
}
