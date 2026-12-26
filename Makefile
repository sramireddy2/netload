# netload build. Run from Linux (WSL): make, make test, make clean.
#
# Build output goes outside the source tree by default so that it stays on the
# Linux filesystem (fast) and is never synced or committed. Override with
# `make BUILD_DIR=...` if needed.
BUILD_DIR  ?= $(HOME)/.cache/netload-build
CORE_BUILD := $(BUILD_DIR)/core
BIN        := $(BUILD_DIR)/bin/netload

export CGO_ENABLED := 1

.PHONY: all build static core test test-core test-go bench bench-check bench-netload bench-measure bench-adapt bench-versus bench-stress clean

all: build

# The Go binary; cgo compiles the C++ core sources in core/ directly.
build:
	go build -o $(BIN) ./cmd/netload
	@echo "built $(BIN)"

# One file with nothing to install beside it: the C and C++ libraries are
# linked in, and Go's own code is used for name lookups instead of the
# system's. This is the file to copy to a server ("netload send" needs
# netload on the other machine too). It runs on any Linux of the same
# processor type.
STATIC_BIN := $(BUILD_DIR)/bin/netload-static
static:
	go build -tags netgo,osusergo -ldflags '-s -w -linkmode external -extldflags "-static"' -o $(STATIC_BIN) ./cmd/netload
	@echo "built $(STATIC_BIN)"

# Native build of the C++ core, for its own tests.
core:
	cmake -S core -B $(CORE_BUILD)
	cmake --build $(CORE_BUILD)

test: test-core test-go

test-core: core
	ctest --test-dir $(CORE_BUILD) --output-on-failure

test-go:
	go vet ./...
	go test ./...

# The test bench (see bench/README.md). Needs root: it creates network namespaces.
bench-check:
	cd bench && python3 -m netbench check

bench:
	cd bench && python3 -m netbench suite

# netload as the load generator, next to the matching iperf3 baselines.
NETLOAD_SCENARIOS ?= cap80 nl-user80 nl-kernel80 nl-both80 cap95 nl-user95 nl-kernel95 nl-both95
bench-netload: build
	cd bench && NETLOAD_BIN=$(BIN) python3 -m netbench suite $(NETLOAD_SCENARIOS)

# Measurement (M3): does netload's own delay estimate follow what an
# independent probe flow sees? Three runs where a queue forms, two where it
# does not.
MEASURE_SCENARIOS ?= nl-track-unlimited nl-track-creep nl-track-cross nl-track-quiet nl-track-slow
bench-measure: build
	cd bench && NETLOAD_BIN=$(BIN) python3 -m netbench suite $(MEASURE_SCENARIOS)

# Control (M4): netload choosing its own rate. The first scenario is the one
# with targets to meet; the rest are reported for information.
ADAPT_SCENARIOS ?= nl-adapt-steady nl-adapt-5m nl-adapt-50m nl-adapt-halve nl-adapt-cross \
	nl-adapt-cross-yield nl-adapt-two nl-adapt-route nl-adapt-jitter10 nl-adapt-jitter20 nl-adapt-shallow
bench-adapt: build
	cd bench && NETLOAD_BIN=$(BIN) python3 -m netbench suite $(ADAPT_SCENARIOS)

# Other senders through the same five conditions as netload (needs the kernel
# modules: modprobe tcp_bbr tcp_vegas tcp_lp tcp_cdg sch_fq_codel).
VERSUS_SENDERS ?= cubic cap80 bbr vegas lp cdg codel
VERSUS_CONDITIONS ?= steady halve cross route jitter loss
bench-versus:
	cd bench && python3 -m netbench suite \
		$(foreach s,$(VERSUS_SENDERS),$(foreach c,$(VERSUS_CONDITIONS),vs-$(s)-$(c)))

# netload outside the conditions it was tuned on.
STRESS_SCENARIOS ?= nl-stress-rtt100 nl-stress-rtt300 nl-stress-1m nl-stress-100m nl-stress-loss1 \
	nl-stress-budget5 nl-stress-budget30 nl-stress-bbr nl-stress-two nl-stress-long
bench-stress: build
	cd bench && NETLOAD_BIN=$(BIN) python3 -m netbench suite $(STRESS_SCENARIOS)

clean:
	rm -rf $(BUILD_DIR)
