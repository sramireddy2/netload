// Delay estimator tests. Time is fake: every test passes in its own clock.
#include "delay_estimator.hpp"

#include "check.hpp"
#include "netload_core.h"

using netload::DelayEstimate;
using netload::DelayEstimator;
using netload::WindowedMin;

namespace {

constexpr uint64_t kMs = 1'000'000ULL;
constexpr uint64_t kSec = 1'000'000'000ULL;

// Feeds one sample every 20 ms from `from` up to (not including) `to`.
void feed(DelayEstimator& d, uint64_t from, uint64_t to, uint64_t rtt) {
    for (uint64_t t = from; t < to; t += 20 * kMs) {
        d.on_sample(t, rtt);
    }
}

void test_windowed_min_forgets_old_values() {
    WindowedMin w(100 * kMs, 10);  // 10 ms slots
    uint64_t v = 0;
    CHECK(!w.get(0, &v));

    w.add(5 * kMs, 30);
    w.add(7 * kMs, 20);
    w.add(8 * kMs, 40);
    CHECK(w.get(8 * kMs, &v));
    CHECK_EQ(v, 20);

    // Still inside the window 94 ms later, gone by 100 ms.
    w.add(95 * kMs, 50);
    CHECK(w.get(99 * kMs, &v));
    CHECK_EQ(v, 20);
    CHECK(w.get(100 * kMs, &v));
    CHECK_EQ(v, 50);
    CHECK(!w.get(300 * kMs, &v));
}

void test_windowed_min_reuses_slots() {
    WindowedMin w(40 * kMs, 4);
    uint64_t v = 0;
    w.add(0, 5);
    // Same bucket index, four slots later: the old value must not survive.
    w.add(40 * kMs, 9);
    CHECK(w.get(40 * kMs, &v));
    CHECK_EQ(v, 9);
}

void test_nothing_measured_yet() {
    DelayEstimator d(0, 0);
    const DelayEstimate e = d.estimate(5 * kSec);
    CHECK(!e.has_baseline);
    CHECK(!e.has_current);
    CHECK_EQ(e.added_ns, 0);
    CHECK_EQ(e.samples, 0);
}

void test_first_sample_is_its_own_baseline() {
    DelayEstimator d(0, 0);
    d.on_sample(kSec, 20 * kMs);
    const DelayEstimate e = d.estimate(kSec);
    CHECK(e.has_baseline && e.has_current);
    CHECK_EQ(e.baseline_ns, 20 * kMs);
    CHECK_EQ(e.current_ns, 20 * kMs);
    CHECK_EQ(e.added_ns, 0);
    CHECK_EQ(e.samples, 1);
}

void test_queue_shows_as_added_delay() {
    DelayEstimator d(0, 0);
    feed(d, 0, 5 * kSec, 20 * kMs);
    // A queue builds: round trips rise to 80 ms and stay there.
    feed(d, 5 * kSec, 6 * kSec, 80 * kMs);
    DelayEstimate e = d.estimate(6 * kSec);
    CHECK_EQ(e.baseline_ns, 20 * kMs);
    CHECK_EQ(e.current_ns, 80 * kMs);
    CHECK_EQ(e.added_ns, 60 * kMs);

    // It drains: the estimate is back to zero within the short window.
    feed(d, 6 * kSec, 6 * kSec + 200 * kMs, 20 * kMs);
    e = d.estimate(6 * kSec + 200 * kMs);
    CHECK_EQ(e.added_ns, 0);
}

void test_single_spike_is_ignored() {
    DelayEstimator d(0, 0);
    feed(d, 0, 2 * kSec, 20 * kMs);
    d.on_sample(2 * kSec, 65 * kMs);  // one stalled sample
    d.on_sample(2 * kSec + 20 * kMs, 20 * kMs);
    CHECK_EQ(d.estimate(2 * kSec + 20 * kMs).added_ns, 0);
}

void test_rise_is_seen_within_the_short_window() {
    DelayEstimator d(0, 0);
    feed(d, 0, 2 * kSec, 20 * kMs);
    // From 2.0 s every sample is 50 ms. The minimum over the last 100 ms
    // still contains a 20 ms sample until the old ones age out.
    feed(d, 2 * kSec, 2 * kSec + 60 * kMs, 50 * kMs);
    CHECK_EQ(d.estimate(2 * kSec + 40 * kMs).added_ns, 0);
    feed(d, 2 * kSec + 60 * kMs, 2 * kSec + 200 * kMs, 50 * kMs);
    CHECK_EQ(d.estimate(2 * kSec + 120 * kMs).added_ns, 30 * kMs);
}

void test_standing_queue_stays_visible_inside_the_window() {
    DelayEstimator d(0, 0);
    feed(d, 0, 2 * kSec, 20 * kMs);
    // 45 s of a queue that never drains: shorter than the 60 s baseline window.
    feed(d, 2 * kSec, 47 * kSec, 45 * kMs);
    const DelayEstimate e = d.estimate(47 * kSec - 20 * kMs);
    CHECK_EQ(e.baseline_ns, 20 * kMs);
    CHECK_EQ(e.added_ns, 25 * kMs);
}

void test_baseline_follows_a_longer_path_after_the_window() {
    DelayEstimator d(0, 0);
    feed(d, 0, 10 * kSec, 20 * kMs);
    // The path changes: 30 ms is the new floor.
    feed(d, 10 * kSec, 40 * kSec, 30 * kMs);

    // Half a minute later the old baseline still stands, so the change is
    // reported as 10 ms of added delay (the cautious direction).
    DelayEstimate e = d.estimate(40 * kSec - 20 * kMs);
    CHECK_EQ(e.baseline_ns, 20 * kMs);
    CHECK_EQ(e.added_ns, 10 * kMs);

    // Once the last 20 ms sample is a full window old, the baseline moves.
    feed(d, 40 * kSec, 80 * kSec, 30 * kMs);
    e = d.estimate(80 * kSec - 20 * kMs);
    CHECK_EQ(e.baseline_ns, 30 * kMs);
    CHECK_EQ(e.added_ns, 0);
}

void test_baseline_follows_a_shorter_path_at_once() {
    DelayEstimator d(0, 0);
    feed(d, 0, 5 * kSec, 30 * kMs);
    d.on_sample(5 * kSec, 12 * kMs);
    const DelayEstimate e = d.estimate(5 * kSec);
    CHECK_EQ(e.baseline_ns, 12 * kMs);
    CHECK_EQ(e.added_ns, 0);
}

void test_silence_removes_current_but_not_baseline() {
    DelayEstimator d(0, 0);
    feed(d, 0, kSec, 20 * kMs);
    const DelayEstimate e = d.estimate(kSec + 500 * kMs);
    CHECK(e.has_baseline);
    CHECK(!e.has_current);
    CHECK_EQ(e.baseline_ns, 20 * kMs);
    CHECK_EQ(e.added_ns, 0);

    // After more than the baseline window of silence, nothing is known.
    const DelayEstimate later = d.estimate(200 * kSec);
    CHECK(!later.has_baseline);
    CHECK(!later.has_current);
}

void test_custom_windows() {
    DelayEstimator d(10 * kSec, 400 * kMs);
    feed(d, 0, kSec, 20 * kMs);
    feed(d, kSec, 12 * kSec, 30 * kMs);
    // A 400 ms current window keeps the value through a 300 ms gap.
    CHECK(d.estimate(12 * kSec + 280 * kMs).has_current);
    // A 10 s baseline window has forgotten the 20 ms samples by now.
    CHECK_EQ(d.estimate(12 * kSec - 20 * kMs).baseline_ns, 30 * kMs);
}

void test_zero_sample_is_ignored() {
    DelayEstimator d(0, 0);
    d.on_sample(0, 0);
    CHECK_EQ(d.estimate(0).samples, 0);
    CHECK(!d.estimate(0).has_baseline);
}

void test_time_going_backwards_is_harmless() {
    DelayEstimator d(0, 0);
    feed(d, 10 * kSec, 11 * kSec, 20 * kMs);
    // A sample stamped earlier than the last one counts as "now".
    d.on_sample(3 * kSec, 15 * kMs);
    DelayEstimate e = d.estimate(11 * kSec);
    CHECK(e.has_baseline && e.has_current);
    CHECK_EQ(e.baseline_ns, 15 * kMs);
    // So does a question about the past.
    e = d.estimate(0);
    CHECK(e.has_baseline);
    CHECK_EQ(e.baseline_ns, 15 * kMs);
}

void test_extreme_inputs() {
    DelayEstimator tiny(1, 1);
    tiny.on_sample(UINT64_MAX - 5, UINT64_MAX);
    DelayEstimate e = tiny.estimate(UINT64_MAX);
    CHECK_EQ(e.samples, 1);
    CHECK_EQ(e.added_ns, 0);

    DelayEstimator huge(UINT64_MAX, UINT64_MAX);
    huge.on_sample(0, 7);
    huge.on_sample(UINT64_MAX, 9);
    e = huge.estimate(UINT64_MAX);
    CHECK(e.has_current);
    CHECK_EQ(e.current_ns, 9);
}

// Told that the path has changed, the estimator starts its baseline from the
// round trip it sees now, at once instead of a window later.
void test_rebase_starts_the_baseline_afresh() {
    DelayEstimator d(0, 0);
    feed(d, 0, 10 * kSec, 20 * kMs);
    feed(d, 10 * kSec, 13 * kSec, 50 * kMs);
    DelayEstimate e = d.estimate(13 * kSec - 20 * kMs);
    CHECK_EQ(e.added_ns, 30 * kMs);

    d.rebase(13 * kSec - 20 * kMs);
    e = d.estimate(13 * kSec - 20 * kMs);
    CHECK(e.has_baseline && e.has_current);
    CHECK_EQ(e.baseline_ns, 50 * kMs);
    CHECK_EQ(e.added_ns, 0);

    // From there it works as ever: a queue shows, a lower sample lowers it.
    feed(d, 13 * kSec, 14 * kSec, 65 * kMs);
    CHECK_EQ(d.estimate(14 * kSec - 20 * kMs).added_ns, 15 * kMs);
    d.on_sample(14 * kSec, 45 * kMs);
    CHECK_EQ(d.estimate(14 * kSec).baseline_ns, 45 * kMs);
}

// With no recent sample there is nothing to start from: the baseline is
// empty until the next one arrives.
void test_rebase_during_silence() {
    DelayEstimator d(0, 0);
    feed(d, 0, 1 * kSec, 20 * kMs);
    d.rebase(5 * kSec);
    DelayEstimate e = d.estimate(5 * kSec);
    CHECK(!e.has_baseline && !e.has_current);
    d.on_sample(5 * kSec, 70 * kMs);
    e = d.estimate(5 * kSec);
    CHECK_EQ(e.baseline_ns, 70 * kMs);
    CHECK_EQ(e.added_ns, 0);
    CHECK_EQ(e.samples, 51);  // the count of samples is not history
}

void test_through_c_abi() {
    nl_delay* d = nl_delay_new(0, 0);
    CHECK(d != nullptr);
    if (d == nullptr) {
        return;
    }
    nl_delay_estimate e{};
    nl_delay_get(d, 0, &e);
    CHECK_EQ(e.flags, 0);

    nl_delay_on_sample(d, 0, 20 * kMs);
    nl_delay_on_sample(d, 300 * kMs, 50 * kMs);
    nl_delay_get(d, 300 * kMs, &e);
    CHECK_EQ(e.flags, NL_DELAY_HAS_BASELINE | NL_DELAY_HAS_CURRENT);
    CHECK_EQ(e.baseline_ns, 20 * kMs);
    CHECK_EQ(e.current_ns, 50 * kMs);
    CHECK_EQ(e.added_ns, 30 * kMs);
    CHECK_EQ(e.samples, 2);

    nl_delay_rebase(d, 300 * kMs);
    nl_delay_get(d, 300 * kMs, &e);
    CHECK_EQ(e.baseline_ns, 50 * kMs);
    CHECK_EQ(e.added_ns, 0);

    nl_delay_get(d, kSec, &e);
    CHECK_EQ(e.flags, NL_DELAY_HAS_BASELINE);
    CHECK_EQ(e.added_ns, 0);

    nl_delay_free(d);
    nl_delay_free(nullptr);  // must be harmless
}

}  // namespace

int main() {
    test_windowed_min_forgets_old_values();
    test_windowed_min_reuses_slots();
    test_nothing_measured_yet();
    test_first_sample_is_its_own_baseline();
    test_queue_shows_as_added_delay();
    test_single_spike_is_ignored();
    test_rise_is_seen_within_the_short_window();
    test_standing_queue_stays_visible_inside_the_window();
    test_baseline_follows_a_longer_path_after_the_window();
    test_baseline_follows_a_shorter_path_at_once();
    test_silence_removes_current_but_not_baseline();
    test_rebase_starts_the_baseline_afresh();
    test_rebase_during_silence();
    test_custom_windows();
    test_zero_sample_is_ignored();
    test_time_going_backwards_is_harmless();
    test_extreme_inputs();
    test_through_c_abi();
    return finish("delay_estimator_test");
}
