// Delay estimator: turns round-trip times into "how much delay is being added
// right now".
//
//   added delay = current round trip - baseline round trip
//
// Both are minimums, because noise in a round-trip time is one-sided: a
// stalled scheduler or a delayed acknowledgement can only make a sample
// larger, never smaller.
//
//   * The baseline is the smallest sample in a long window (a minute by
//     default): the round trip when the queue was empty.
//   * The current value is the smallest sample in a short window (100 ms by
//     default): what the path costs now, with isolated spikes removed.
//
// A long baseline window errs on the safe side. If the path gets longer, the
// old, lower baseline makes the extra delay look like a queue until it ages
// out, so the sender is too cautious for a while. A short window fails the
// other way: a queue that never drains becomes the new "normal".
//
// Like the rest of the core, this has no clock: every call passes in the
// current time. Not thread-safe.
#ifndef NETLOAD_DELAY_ESTIMATOR_HPP
#define NETLOAD_DELAY_ESTIMATOR_HPP

#include <cstddef>
#include <cstdint>

namespace netload {

// Minimum of the values added within the last `window_ns`.
//
// Time is cut into `buckets` equal slots and one minimum is kept per slot, so
// memory is fixed and old values drop out a slot at a time. The window
// therefore covers between (buckets - 1) / buckets of `window_ns` and all of
// it, depending on how far into the current slot `now` is.
class WindowedMin {
public:
    static constexpr size_t kMaxBuckets = 64;
    static constexpr uint64_t kMaxWindowNs = 3'600'000'000'000ULL;  // 1 hour

    WindowedMin(uint64_t window_ns, size_t buckets);

    void add(uint64_t now_ns, uint64_t value);

    // Writes the minimum to `*out` and returns true, or returns false if no
    // value was added within the window.
    bool get(uint64_t now_ns, uint64_t* out) const;

    // Forgets every value.
    void clear();

    uint64_t window_ns() const { return slot_ns_ * buckets_; }

private:
    uint64_t slot_ns_;
    size_t buckets_;
    // Slot number each bucket currently holds, plus one; zero means empty.
    uint64_t held_[kMaxBuckets];
    uint64_t min_[kMaxBuckets];
};

struct DelayEstimate {
    bool has_baseline = false;
    bool has_current = false;
    uint64_t baseline_ns = 0;
    uint64_t current_ns = 0;
    // current - baseline, never negative. Meaningful only when both exist.
    uint64_t added_ns = 0;
    // Samples accepted so far.
    uint64_t samples = 0;
};

class DelayEstimator {
public:
    static constexpr uint64_t kDefaultBaselineWindowNs = 60'000'000'000ULL;  // 60 s
    static constexpr uint64_t kDefaultCurrentWindowNs = 100'000'000ULL;      // 100 ms

    // A window of zero selects the default.
    DelayEstimator(uint64_t baseline_window_ns, uint64_t current_window_ns);

    // Records one round-trip time measured at `now_ns`. A value of zero means
    // "no measurement yet" and is ignored.
    void on_sample(uint64_t now_ns, uint64_t rtt_ns);

    // The estimate as of `now_ns`. If no sample arrived within the short
    // window (the connection is idle, or probes are being lost), there is no
    // current value and so no added delay, but the baseline is still reported.
    DelayEstimate estimate(uint64_t now_ns) const;

    // Starts the baseline afresh from the current round trip. For when the
    // path itself has changed and the old baseline describes a path that no
    // longer exists (the rate controller says when: ControlEvent::kRebase).
    void rebase(uint64_t now_ns);

private:
    // Time never runs backwards inside the estimator.
    uint64_t clamp(uint64_t now_ns) const { return now_ns < last_ns_ ? last_ns_ : now_ns; }

    WindowedMin baseline_;
    WindowedMin current_;
    uint64_t last_ns_ = 0;
    uint64_t samples_ = 0;
};

}  // namespace netload

#endif  // NETLOAD_DELAY_ESTIMATOR_HPP
