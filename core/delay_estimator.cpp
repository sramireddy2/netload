#include "delay_estimator.hpp"

namespace netload {

namespace {

// Slots per window. The baseline drops one second at a time out of a minute;
// the current value drops 10 ms at a time out of 100 ms.
constexpr size_t kBaselineBuckets = 60;
constexpr size_t kCurrentBuckets = 10;

}  // namespace

WindowedMin::WindowedMin(uint64_t window_ns, size_t buckets) : held_{}, min_{} {
    if (buckets < 1) {
        buckets = 1;
    }
    if (buckets > kMaxBuckets) {
        buckets = kMaxBuckets;
    }
    if (window_ns > kMaxWindowNs) {
        window_ns = kMaxWindowNs;
    }
    buckets_ = buckets;
    slot_ns_ = window_ns / buckets;
    if (slot_ns_ == 0) {
        slot_ns_ = 1;
    }
}

void WindowedMin::add(uint64_t now_ns, uint64_t value) {
    const uint64_t slot = now_ns / slot_ns_;
    const size_t i = static_cast<size_t>(slot % buckets_);
    if (held_[i] != slot + 1) {
        held_[i] = slot + 1;
        min_[i] = value;
    } else if (value < min_[i]) {
        min_[i] = value;
    }
}

bool WindowedMin::get(uint64_t now_ns, uint64_t* out) const {
    const uint64_t slot = now_ns / slot_ns_;
    bool found = false;
    uint64_t best = 0;
    for (size_t i = 0; i < buckets_; ++i) {
        if (held_[i] == 0) {
            continue;
        }
        const uint64_t held = held_[i] - 1;
        if (held > slot || slot - held >= buckets_) {
            continue;  // from the future (a clock that went backwards) or too old
        }
        if (!found || min_[i] < best) {
            best = min_[i];
            found = true;
        }
    }
    if (found) {
        *out = best;
    }
    return found;
}

void WindowedMin::clear() {
    for (size_t i = 0; i < kMaxBuckets; ++i) {
        held_[i] = 0;
    }
}

DelayEstimator::DelayEstimator(uint64_t baseline_window_ns, uint64_t current_window_ns)
    : baseline_(baseline_window_ns != 0 ? baseline_window_ns : kDefaultBaselineWindowNs,
                kBaselineBuckets),
      current_(current_window_ns != 0 ? current_window_ns : kDefaultCurrentWindowNs,
               kCurrentBuckets) {}

void DelayEstimator::on_sample(uint64_t now_ns, uint64_t rtt_ns) {
    if (rtt_ns == 0) {
        return;
    }
    now_ns = clamp(now_ns);
    last_ns_ = now_ns;
    baseline_.add(now_ns, rtt_ns);
    current_.add(now_ns, rtt_ns);
    ++samples_;
}

void DelayEstimator::rebase(uint64_t now_ns) {
    now_ns = clamp(now_ns);
    uint64_t current = 0;
    const bool has_current = current_.get(now_ns, &current);
    baseline_.clear();
    if (has_current) {
        baseline_.add(now_ns, current);
    }
}

DelayEstimate DelayEstimator::estimate(uint64_t now_ns) const {
    now_ns = clamp(now_ns);
    DelayEstimate e;
    e.samples = samples_;
    e.has_baseline = baseline_.get(now_ns, &e.baseline_ns);
    e.has_current = current_.get(now_ns, &e.current_ns);
    if (e.has_baseline && e.has_current && e.current_ns > e.baseline_ns) {
        e.added_ns = e.current_ns - e.baseline_ns;
    }
    return e;
}

}  // namespace netload
