#include "token_bucket.hpp"

#include <algorithm>

namespace netload {

TokenBucket::TokenBucket(uint64_t rate_bytes_per_s, uint64_t depth_ns, uint64_t now_ns)
    : rate_(std::min(rate_bytes_per_s, kMaxRate)),
      depth_ns_(std::min(depth_ns, kMaxDepthNs)),
      last_ns_(now_ns),
      tokens_(0) {}

// Adds the tokens earned since the last call. Does not apply the cap: take()
// does that, because the cap depends on the caller's quantum.
void TokenBucket::accrue(uint64_t now_ns) {
    if (now_ns <= last_ns_) {
        return;  // time did not advance (or went backwards): earn nothing
    }
    // Idle time beyond the depth cannot add usable tokens, so clamp it; this
    // also bounds the product below.
    const uint64_t elapsed = std::min(now_ns - last_ns_, kMaxDepthNs);
    tokens_ += static_cast<u128>(elapsed) * rate_;
    last_ns_ = now_ns;
}

void TokenBucket::set_rate(uint64_t rate_bytes_per_s, uint64_t now_ns) {
    accrue(now_ns);  // settle up at the old rate first
    rate_ = std::min(rate_bytes_per_s, kMaxRate);
}

void TokenBucket::set_depth(uint64_t depth_ns) {
    depth_ns_ = std::min(depth_ns, kMaxDepthNs);
}

uint64_t TokenBucket::take(uint64_t now_ns, uint64_t want, uint64_t quantum, uint64_t* wait_ns) {
    if (wait_ns != nullptr) {
        *wait_ns = 0;
    }
    if (want == 0) {
        return 0;
    }
    if (quantum == 0) {
        quantum = 1;
    }

    accrue(now_ns);

    // The cap is the depth, but never less than one quantum: otherwise a slow
    // rate with a short depth could never save up enough for a single packet.
    const u128 cap = std::max(static_cast<u128>(rate_) * depth_ns_,
                              static_cast<u128>(quantum) * kScale);
    tokens_ = std::min(tokens_, cap);

    const uint64_t available = static_cast<uint64_t>(tokens_ / kScale);

    uint64_t grant;
    if (want < quantum) {
        grant = available >= want ? want : 0;
    } else {
        grant = std::min(available, want);
        grant -= grant % quantum;
    }

    if (grant > 0) {
        tokens_ -= static_cast<u128>(grant) * kScale;
        return grant;
    }

    if (wait_ns != nullptr) {
        if (rate_ == 0) {
            *wait_ns = kWaitForever;
        } else {
            const uint64_t need = std::min(want, quantum);
            const u128 missing = static_cast<u128>(need) * kScale - tokens_;
            const u128 wait = (missing + rate_ - 1) / rate_;  // round up
            *wait_ns = wait >= kWaitForever ? kWaitForever - 1 : static_cast<uint64_t>(wait);
        }
    }
    return 0;
}

}  // namespace netload
