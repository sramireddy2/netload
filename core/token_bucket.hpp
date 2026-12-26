// Token bucket: decides how many bytes may be sent right now.
//
// Tokens are bytes. They accumulate at `rate` bytes per second up to a cap
// (the "depth"), and sending spends them. The depth is given as a time: a
// depth of 5 ms means the bucket holds at most 5 ms worth of traffic at the
// current rate. That bounds the largest burst a late caller can send while
// letting it catch up after short delays.
//
// The bucket has no clock and no thread. Every call passes in the current
// time, and tokens are added lazily for the time elapsed since the last call.
// That makes it exact and fully deterministic under test.
//
// Not thread-safe: use one bucket from one thread at a time.
#ifndef NETLOAD_TOKEN_BUCKET_HPP
#define NETLOAD_TOKEN_BUCKET_HPP

#include <cstdint>

namespace netload {

class TokenBucket {
public:
    // Returned as the wait time when the rate is zero: tokens never arrive.
    static constexpr uint64_t kWaitForever = UINT64_MAX;
    // Limits that keep the internal arithmetic far from overflow.
    static constexpr uint64_t kMaxRate = 1'000'000'000'000ULL;   // bytes/s (8 Tbit/s)
    static constexpr uint64_t kMaxDepthNs = 60'000'000'000ULL;   // 60 s

    // Starts empty at time `now_ns`.
    TokenBucket(uint64_t rate_bytes_per_s, uint64_t depth_ns, uint64_t now_ns);

    // Changes the rate. Tokens already earned are kept (and re-capped to the
    // new depth on the next take).
    void set_rate(uint64_t rate_bytes_per_s, uint64_t now_ns);

    // Asks to send up to `want` bytes at time `now_ns`. Returns how many may
    // go now and spends them.
    //
    // Grants are whole multiples of `quantum` (one packet's payload), so the
    // sender never emits a stream of half-full packets. The exception is a
    // request smaller than one quantum (the tail of a transfer), which is
    // granted exactly once enough tokens exist.
    //
    // If nothing can go now, returns 0 and sets `*wait_ns` to how long until
    // the smallest useful grant is available.
    uint64_t take(uint64_t now_ns, uint64_t want, uint64_t quantum, uint64_t* wait_ns);

    // Changes the depth. Tokens beyond the new depth are dropped on the next
    // take. A sender whose rate changes a lot uses this to keep room for a
    // couple of packets at low rates without allowing long bursts at high ones.
    void set_depth(uint64_t depth_ns);

    uint64_t rate() const { return rate_; }

private:
    __extension__ typedef unsigned __int128 u128;
    // Tokens are stored as bytes * 1e9, so that elapsed_ns * rate adds exactly.
    static constexpr uint64_t kScale = 1'000'000'000ULL;

    void accrue(uint64_t now_ns);

    uint64_t rate_;
    uint64_t depth_ns_;
    uint64_t last_ns_;
    u128 tokens_;
};

}  // namespace netload

#endif  // NETLOAD_TOKEN_BUCKET_HPP
