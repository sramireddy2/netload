// Token bucket tests. Time is a plain number the test advances by hand, so
// every result is exact and repeatable.
#include "token_bucket.hpp"

#include "check.hpp"

using netload::TokenBucket;

namespace {

constexpr uint64_t kMs = 1'000'000;        // ns
constexpr uint64_t kSec = 1'000'000'000;   // ns
constexpr uint64_t kRate = 2'000'000;      // bytes/s (16 Mbit/s)
constexpr uint64_t kDepth = 5 * kMs;       // holds 10,000 bytes at kRate
constexpr uint64_t kQuantum = 1448;        // one packet's payload
constexpr uint64_t kLots = 1 << 20;

void test_starts_empty() {
    TokenBucket b(kRate, kDepth, 0);
    uint64_t wait = 0;
    CHECK_EQ(b.take(0, kLots, kQuantum, &wait), 0);
    CHECK_EQ(wait, 724'000);  // 1448 bytes at 2 MB/s
}

// A caller that sleeps exactly as told gets exactly the configured rate.
void test_long_run_rate_is_exact() {
    TokenBucket b(kRate, kDepth, 0);
    uint64_t now = 0, total = 0, grants = 0;
    while (now < 10 * kSec) {
        uint64_t wait = 0;
        const uint64_t got = b.take(now, kLots, kQuantum, &wait);
        if (got == 0) {
            now += wait;
        } else {
            total += got;
            ++grants;
            CHECK_EQ(got % kQuantum, 0);
        }
    }
    const uint64_t ideal = kRate * 10;
    CHECK(total <= ideal + kQuantum);
    CHECK(total + 2 * kQuantum >= ideal);
    CHECK(grants > 13000);  // about one packet per wake-up
}

// After a long idle spell the burst is capped at the depth.
void test_burst_is_capped_at_depth() {
    TokenBucket b(kRate, kDepth, 0);
    uint64_t wait = 0;
    // Depth holds 10,000 bytes: six whole packets (8,688 bytes).
    CHECK_EQ(b.take(1 * kSec, kLots, kQuantum, &wait), 8688);
    // 1,312 bytes are left; the next packet needs 136 more: 68 microseconds.
    CHECK_EQ(b.take(1 * kSec, kLots, kQuantum, &wait), 0);
    CHECK_EQ(wait, 68'000);
}

// A caller that wakes late every time cannot burst past the depth, and
// therefore falls short of the rate. This is the trade-off the depth sets.
void test_late_caller_is_bounded_per_wake() {
    TokenBucket b(kRate, kDepth, 0);
    uint64_t total = 0;
    for (uint64_t now = 20 * kMs; now <= 1 * kSec; now += 20 * kMs) {
        uint64_t wait = 0;
        const uint64_t got = b.take(now, kLots, kQuantum, &wait);
        CHECK(got <= 10'000);
        total += got;
    }
    CHECK(total < kRate / 2);  // woke every 20 ms with a 5 ms depth: most is lost
}

// The last bytes of a transfer are smaller than a packet and must still go.
void test_tail_smaller_than_quantum() {
    TokenBucket b(kRate, kDepth, 0);
    uint64_t wait = 0;
    CHECK_EQ(b.take(0, 100, kQuantum, &wait), 0);
    CHECK_EQ(wait, 50'000);  // 100 bytes at 2 MB/s
    CHECK_EQ(b.take(50'000, 100, kQuantum, &wait), 100);
    CHECK_EQ(wait, 0);
}

void test_never_grants_more_than_wanted() {
    TokenBucket b(kRate, kDepth, 0);
    uint64_t wait = 0;
    CHECK_EQ(b.take(1 * kSec, 2 * kQuantum, kQuantum, &wait), 2 * kQuantum);
    CHECK_EQ(b.take(1 * kSec, 0, kQuantum, &wait), 0);
    CHECK_EQ(wait, 0);  // asking for nothing is not a reason to wait
}

void test_set_rate() {
    TokenBucket b(kRate, kDepth, 0);
    uint64_t wait = 0;
    b.set_rate(kRate / 2, 0);
    CHECK_EQ(b.rate(), kRate / 2);
    CHECK_EQ(b.take(0, kLots, kQuantum, &wait), 0);
    CHECK_EQ(wait, 1'448'000);  // half the rate, twice the wait

    // Tokens earned before a rate cut are re-capped to the new, smaller depth.
    TokenBucket c(kRate, kDepth, 0);
    c.set_rate(kRate / 10, 1 * kSec);  // depth is now 1,000 bytes: under one packet
    CHECK_EQ(c.take(1 * kSec, kLots, kQuantum, &wait), kQuantum);  // cap never below a quantum
    CHECK_EQ(c.take(1 * kSec, kLots, kQuantum, &wait), 0);
}

void test_zero_rate_waits_forever() {
    TokenBucket b(0, kDepth, 0);
    uint64_t wait = 0;
    CHECK_EQ(b.take(10 * kSec, kLots, kQuantum, &wait), 0);
    CHECK_EQ(wait, TokenBucket::kWaitForever);
    b.set_rate(kRate, 10 * kSec);
    CHECK_EQ(b.take(10 * kSec + 724'000, kLots, kQuantum, &wait), kQuantum);
}

void test_time_going_backwards_is_harmless() {
    TokenBucket b(kRate, kDepth, 1 * kSec);
    uint64_t wait = 0;
    CHECK_EQ(b.take(500 * kMs, kLots, kQuantum, &wait), 0);  // earlier than creation
    CHECK_EQ(wait, 724'000);
    CHECK_EQ(b.take(1 * kSec + 724'000, kLots, kQuantum, &wait), kQuantum);
}

// A slow rate with a short depth must still be able to save up one packet.
void test_depth_below_one_quantum_still_progresses() {
    TokenBucket b(8000, kDepth, 0);  // 64 kbit/s: the depth holds only 40 bytes
    uint64_t wait = 0;
    CHECK_EQ(b.take(0, kLots, kQuantum, &wait), 0);
    CHECK_EQ(wait, 181 * kMs);  // 1448 bytes at 8,000 bytes/s
    CHECK_EQ(b.take(181 * kMs, kLots, kQuantum, &wait), kQuantum);
}

void test_extreme_inputs_do_not_overflow() {
    TokenBucket b(UINT64_MAX, UINT64_MAX, 0);
    uint64_t wait = 0;
    const uint64_t got = b.take(UINT64_MAX, UINT64_MAX, 1, &wait);
    CHECK(got > 0);
    CHECK_EQ(b.rate(), TokenBucket::kMaxRate);
    CHECK_EQ(b.take(UINT64_MAX, 10, 0, &wait) <= 10, 1);  // quantum 0 is treated as 1
}

// A deeper bucket lets a late caller catch up further; a shallower one drops
// what it can no longer hold.
void test_set_depth() {
    TokenBucket b(kRate, kDepth, 0);
    uint64_t wait = 0;
    b.set_depth(20 * kMs);  // now holds 40,000 bytes: 27 whole packets
    CHECK_EQ(b.take(1 * kSec, kLots, kQuantum, &wait), 27 * kQuantum);
    b.set_depth(1 * kMs);   // holds 2,000 bytes: one packet
    CHECK_EQ(b.take(2 * kSec, kLots, kQuantum, &wait), 1 * kQuantum);
    b.set_depth(UINT64_MAX);  // clamped, not overflowing
    CHECK(b.take(3 * kSec, kLots, kQuantum, &wait) > 0);
}

}  // namespace

int main() {
    test_starts_empty();
    test_long_run_rate_is_exact();
    test_burst_is_capped_at_depth();
    test_late_caller_is_bounded_per_wake();
    test_tail_smaller_than_quantum();
    test_never_grants_more_than_wanted();
    test_set_rate();
    test_zero_rate_waits_forever();
    test_time_going_backwards_is_harmless();
    test_depth_below_one_quantum_still_progresses();
    test_extreme_inputs_do_not_overflow();
    test_set_depth();
    return finish("token_bucket_test");
}
