// Rate controller tests. Time is a plain number, and the "network" is a small
// model of a bottleneck link, so every result is exact and repeatable.
#include "rate_controller.hpp"

#include <algorithm>
#include <cmath>
#include <deque>
#include <vector>

#include "check.hpp"
#include "delay_estimator.hpp"
#include "netload_core.h"

using netload::ControlEvent;
using netload::ControlInput;
using netload::ControllerConfig;
using netload::ControlOutput;
using netload::ControlState;
using netload::DelayEstimator;
using netload::RateController;

namespace {

constexpr uint64_t kMs = 1'000'000;       // ns
constexpr uint64_t kSec = 1'000'000'000;  // ns
constexpr uint64_t kTick = 20 * kMs;
constexpr uint64_t kMbit = 125'000;       // bytes/s

// A reading under the threshold, with the sender keeping up.
ControlInput calm() {
    ControlInput in;
    in.has_delay = true;
    in.added_ns = 1 * kMs;
    return in;
}

ControlInput delayed(uint64_t added_ms) {
    ControlInput in = calm();
    in.added_ns = added_ms * kMs;
    return in;
}

// Runs `c` for `duration` with the same input every tick, starting at `*now`.
ControlOutput run(RateController& c, uint64_t* now, uint64_t duration, const ControlInput& in) {
    ControlOutput out;
    for (const uint64_t end = *now + duration; *now < end; *now += kTick) {
        out = c.tick(*now, in);
    }
    return out;
}

bool near(double value, double want, double tolerance) {
    return std::fabs(value - want) <= tolerance * want;
}

// ---------------------------------------------------------------------------
// The rule itself, one piece at a time.

void test_starts_at_start_rate_and_threshold() {
    RateController c{ControllerConfig{}};
    CHECK_EQ(c.rate(), 1 * kMbit);
    CHECK_EQ(c.threshold_ns(), 10 * kMs);  // two thirds of 15 ms
    CHECK(c.state() == ControlState::kStartup);
}

void test_startup_doubles_every_second() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 3 * kSec + kTick, calm());
    CHECK(near(static_cast<double>(c.rate()), 8.0 * kMbit, 0.001));
    CHECK(c.state() == ControlState::kStartup);
}

void test_first_cut_ends_startup_and_cuts_to_85_percent() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 2 * kSec, calm());
    const double before = static_cast<double>(c.rate());
    const ControlOutput out = c.tick(now, delayed(11));
    CHECK(out.event == ControlEvent::kCutDelay);
    CHECK(out.state == ControlState::kSteady);
    CHECK(near(static_cast<double>(out.rate), 0.85 * before, 0.001));
}

void test_at_threshold_is_not_over() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    const ControlOutput out = run(c, &now, kSec, delayed(10));
    CHECK(out.event == ControlEvent::kNone);
    CHECK(c.state() == ControlState::kStartup);
    CHECK(c.rate() > 1 * kMbit);
}

// After a cut the rate stays put until the queue has drained, then returns to
// where the trouble appeared along a curve that flattens as it gets there.
void test_climb_waits_for_the_drain_then_returns_to_the_limit() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 2 * kSec, calm());
    const double limit = static_cast<double>(c.rate());  // 3.9 Mbit/s
    c.tick(now, delayed(11));
    now += kTick;
    CHECK(near(static_cast<double>(c.rate()), 0.85 * limit, 0.001));
    // Under the threshold but not yet calm: the queue is still draining.
    run(c, &now, 1 * kSec, delayed(8));
    CHECK(near(static_cast<double>(c.rate()), 0.85 * limit, 0.001));
    // Calm: the curve starts here. The cut took 0.59 Mbit/s, so the way back
    // takes cbrt(0.59 / 0.2) = 1.436 s.
    const uint64_t from = now;
    run(c, &now, from + 720 * kMs + kTick - now, delayed(4));
    CHECK(near(static_cast<double>(c.rate()), limit * (1 - 0.15 * 0.125), 0.002));
    run(c, &now, from + 1420 * kMs + kTick - now, delayed(4));
    CHECK(near(static_cast<double>(c.rate()), limit, 0.002));
    CHECK(c.state() == ControlState::kSteady);
}

// A queue that will not quite drain does not hold the rate down for ever:
// after a second and a half the climb starts anyway.
void test_drain_wait_is_bounded() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 2 * kSec, calm());
    c.tick(now, delayed(11));
    const uint64_t cut_at = now;
    now += kTick;
    const uint64_t after_cut = c.rate();
    run(c, &now, cut_at + 1480 * kMs - now, delayed(8));
    CHECK_EQ(c.rate(), after_cut);
    run(c, &now, 500 * kMs, delayed(8));
    CHECK(c.rate() > after_cut);
}

// Back at the limit the controller tests it: 1% past, then twice as far each
// half second the delay stays calm. Past 8% the limit is out of date and the
// rate doubles again.
void test_tests_the_limit_then_restarts_doubling() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 2 * kSec, calm());
    const double limit = static_cast<double>(c.rate());
    c.tick(now, delayed(11));
    now += kTick;
    const uint64_t from = now;  // calm from the first tick: the curve starts here
    const uint64_t back = from + 1436 * kMs;  // cbrt(0.59 / 0.2) s
    run(c, &now, back + 200 * kMs - now, calm());
    CHECK(near(static_cast<double>(c.rate()), 1.01 * limit, 0.002));
    run(c, &now, back + 700 * kMs - now, calm());
    CHECK(near(static_cast<double>(c.rate()), 1.02 * limit, 0.002));
    // A reading that is not calm stops the steps, however long it lasts...
    run(c, &now, 2 * kSec, delayed(8));
    CHECK(near(static_cast<double>(c.rate()), 1.02 * limit, 0.002));
    CHECK(c.state() == ControlState::kSteady);
    // ...and they resume where they stopped.
    run(c, &now, 200 * kMs, calm());
    CHECK(near(static_cast<double>(c.rate()), 1.04 * limit, 0.002));
    run(c, &now, 500 * kMs, calm());
    CHECK(near(static_cast<double>(c.rate()), 1.08 * limit, 0.002));
    CHECK(c.state() == ControlState::kSteady);
    run(c, &now, 500 * kMs, calm());
    CHECK(c.state() == ControlState::kStartup);
    const double before = static_cast<double>(c.rate());
    run(c, &now, 1 * kSec, calm());
    CHECK(near(static_cast<double>(c.rate()), 2.0 * before, 0.01));
}

// A step past the limit only counts if the sender really sent that fast. An
// allowance nobody used has tested nothing, however calm the delay stayed.
void test_limit_test_needs_the_rate_to_be_sent() {
    for (const bool sends_it : {false, true}) {
        RateController c{ControllerConfig{}};
        uint64_t now = 0;
        run(c, &now, 2 * kSec, calm());
        const double limit = static_cast<double>(c.rate());
        c.tick(now, delayed(11));
        now += kTick;
        run(c, &now, 1600 * kMs, calm());  // back at the limit, 1% past it
        CHECK(near(static_cast<double>(c.rate()), 1.01 * limit, 0.002));
        ControlInput in = calm();
        in.has_rates = true;
        in.rate_window_ns = 200 * kMs;
        in.sent_rate = static_cast<uint64_t>((sends_it ? 1.015 : 0.97) * limit);
        in.delivered_rate = in.sent_rate;
        run(c, &now, 3 * kSec, in);
        if (sends_it) {
            // 1% and 2% were really sent; 4% was not, so it stops there.
            CHECK(near(static_cast<double>(c.rate()), 1.04 * limit, 0.002));
        } else {
            CHECK(near(static_cast<double>(c.rate()), 1.01 * limit, 0.002));
            CHECK(c.state() == ControlState::kSteady);
        }
    }
}

// A rate that was sent for a whole wait with the delay calm is known to fit:
// the next limit is not set below it by one low reading of what got through.
// A reading far below it is believed: the link shrank.
void test_proved_rate_is_the_least_the_next_limit_can_be() {
    struct Case { double delivered; double keeps; };  // both as multiples of the old limit
    for (const Case& k : {Case{0.96, 1.01 * 0.95}, Case{1.015, 1.015 * 0.95}, Case{0.60, 0.60 * 0.95}}) {
        RateController c{ControllerConfig{}};
        uint64_t now = 0;
        run(c, &now, 2 * kSec, calm());
        const double limit = static_cast<double>(c.rate());
        c.tick(now, delayed(11));
        now += kTick;
        run(c, &now, 2200 * kMs, calm());  // 1% proved, now 2% past the limit
        CHECK(near(static_cast<double>(c.rate()), 1.02 * limit, 0.002));
        ControlInput in = delayed(11);
        in.has_rates = true;
        in.rate_window_ns = 200 * kMs;
        in.sent_rate = c.rate();
        in.delivered_rate = static_cast<uint64_t>(k.delivered * limit);
        const ControlOutput out = c.tick(now, in);
        CHECK(out.event == ControlEvent::kCutDelay);
        CHECK(near(static_cast<double>(out.rate), k.keeps * limit, 0.002));
    }
}

// A cut sends the test back to its first step, unless most of the push got
// through: then the limit was this transfer's share, not the link's, and the
// next test resumes where this one stopped.
void test_test_resumes_where_pushing_was_working() {
    for (const double got : {1.07, 1.01}) {  // delivered, as a multiple of the limit
        RateController c{ControllerConfig{}};
        uint64_t now = 0;
        run(c, &now, 2 * kSec, calm());
        const double limit = static_cast<double>(c.rate());
        c.tick(now, delayed(11));
        now += kTick;
        run(c, &now, 3200 * kMs, calm());  // 1%, 2%, 4% proved, now 8% past
        CHECK(near(static_cast<double>(c.rate()), 1.08 * limit, 0.002));
        ControlInput in = delayed(11);
        in.has_rates = true;
        in.rate_window_ns = 200 * kMs;
        in.sent_rate = c.rate();
        in.delivered_rate = static_cast<uint64_t>(got * limit);
        CHECK(c.tick(now, in).event == ControlEvent::kCutDelay);
        now += kTick;
        const double new_limit = std::max(got, 1.04) * limit;  // 4% was proved to fit
        run(c, &now, 2 * kSec, calm());
        // Back at the new limit: 8% past it at once if pushing worked, 1%
        // (then 2%) if it did not.
        if (got > 1.04) {
            CHECK(static_cast<double>(c.rate()) >= 1.08 * new_limit * 0.998);
        } else {
            CHECK(static_cast<double>(c.rate()) <= 1.021 * new_limit);
        }
    }
}

// A queue that has just appeared is cut by what empties it within one wait
// between cuts: 1.5 times the delay over the wait, between 5% and 15%.
void test_fresh_queue_cut_is_sized_to_the_queue() {
    struct Case { uint64_t added_ms; double keeps; };
    for (const Case& k : {Case{11, 0.95}, Case{30, 0.91}, Case{100, 0.85}}) {
        RateController c{ControllerConfig{}};
        uint64_t now = 0;
        run(c, &now, 2 * kSec, calm());
        c.tick(now, delayed(11));  // ends startup
        now += kTick;
        run(c, &now, 1 * kSec, calm());
        const double before = static_cast<double>(c.rate());
        const ControlOutput out = c.tick(now, delayed(k.added_ms));
        CHECK(out.event == ControlEvent::kCutDelay);
        CHECK(near(static_cast<double>(out.rate), k.keeps * before, 0.001));
        // Still over half a second later: the same queue, the full cut.
        now += 500 * kMs;
        const double held = static_cast<double>(c.rate());
        CHECK(near(static_cast<double>(c.tick(now, delayed(k.added_ms)).rate), 0.85 * held, 0.001));
    }
    // On a long path the wait is longer, so the same queue needs less.
    RateController far{ControllerConfig{}};
    uint64_t now = 0;
    run(far, &now, 2 * kSec, calm());
    far.tick(now, delayed(11));
    now += kTick;
    run(far, &now, 1400 * kMs, calm());
    const double before = static_cast<double>(far.rate());
    ControlInput in = delayed(100);
    in.base_rtt_ns = 300 * kMs;  // wait 1.3 s: 1.5 * 100 / 1300 = 11.5%
    CHECK(near(static_cast<double>(far.tick(now, in).rate), (1 - 0.1154) * before, 0.001));

    // On a slow link a queue is a few large packets, so the delay is known
    // only to within a packet or two: the cut allows for two more.
    RateController slow{ControllerConfig{}};
    now = 0;
    run(slow, &now, 2 * kSec, calm());
    slow.tick(now, delayed(11));
    now += kTick;
    run(slow, &now, 1 * kSec, calm());
    const double was = static_cast<double>(slow.rate());
    ControlInput coarse = delayed(11);
    coarse.packet_ns = 14 * kMs;  // 1 Mbit/s: 1.5 * (11 + 28) / 500 = 11.7%
    CHECK(near(static_cast<double>(slow.tick(now, coarse).rate), (1 - 0.117) * was, 0.001));
}

// The way back to the limit depends on how many bits per second the cut took,
// not on the limit: a small transfer is back, and testing, sooner.
void test_small_transfer_returns_sooner() {
    double back_s[2] = {0, 0};
    int i = 0;
    for (const uint64_t mbit : {1, 16}) {
        ControllerConfig cfg;
        cfg.start_rate = mbit * kMbit;
        RateController c{cfg};
        uint64_t now = 0;
        ControlInput first = delayed(40);  // too much to wait out: ends startup at once
        c.tick(now, first);
        now += kTick;
        run(c, &now, 6 * kSec, delayed(8));  // back at the limit, 1% past it, not stepping
        const double limit = static_cast<double>(c.rate());
        c.tick(now, delayed(11));  // a fresh queue: 5%, and this rate is the new limit
        now += kTick;
        const uint64_t from = now;
        // Past the limit means the way back is over and the test has begun.
        while (static_cast<double>(c.rate()) < 1.001 * limit && now < from + 10 * kSec) {
            c.tick(now, calm());
            now += kTick;
        }
        back_s[i++] = static_cast<double>(now - from) / 1e9;
    }
    CHECK(back_s[0] >= 0.62 && back_s[0] <= 0.70);  // cbrt(0.0505 / 0.2) = 0.63 s
    CHECK(back_s[1] >= 1.58 && back_s[1] <= 1.66);  // cbrt(0.808 / 0.2) = 1.59 s
}

// Startup survives a cut it did not cause: with nine tenths of what was sent
// getting through, the overload is slight and most likely someone else's.
void test_startup_survives_a_slight_overload() {
    for (const bool slight : {true, false}) {
        RateController c{ControllerConfig{}};
        uint64_t now = 0;
        run(c, &now, 2 * kSec, calm());
        const double before = static_cast<double>(c.rate());
        ControlInput in = delayed(11);
        in.has_rates = true;
        in.rate_window_ns = 200 * kMs;
        in.sent_rate = c.rate();
        in.delivered_rate = static_cast<uint64_t>((slight ? 0.95 : 0.80) * before);
        const ControlOutput out = c.tick(now, in);
        now += kTick;
        CHECK(out.event == ControlEvent::kCutDelay);
        CHECK(near(static_cast<double>(out.rate), 0.85 * (slight ? 0.95 : 0.80) * before, 0.001));
        CHECK(out.state == (slight ? ControlState::kStartup : ControlState::kSteady));
        if (slight) {
            const double low = static_cast<double>(c.rate());
            run(c, &now, 1 * kSec, calm());
            CHECK(near(static_cast<double>(c.rate()), 2.0 * low, 0.01));  // still doubling
            CHECK(c.state() == ControlState::kStartup);
        }
    }
    // Switched off, every cut ends startup.
    ControllerConfig cfg;
    cfg.startup_stay_fraction = 2.0;
    RateController c{cfg};
    ControlInput in = delayed(11);
    in.has_rates = true;
    in.rate_window_ns = 200 * kMs;
    in.sent_rate = c.rate();
    in.delivered_rate = c.rate();
    CHECK(c.tick(0, in).state == ControlState::kSteady);
}

// A transfer that starts while someone else's queue is at its peak has no
// rates yet to judge by. It waits for them (up to a second) instead of
// cutting, and then the usual rule applies: most of what it sent got
// through, so it keeps doubling.
void test_first_moments_wait_for_rates() {
    RateController c{ControllerConfig{}};
    const uint64_t start = c.rate();
    uint64_t now = 0;
    for (; now < 300 * kMs; now += kTick) {
        const ControlOutput out = c.tick(now, delayed(12));
        CHECK(out.event == ControlEvent::kNone);
        CHECK_EQ(out.rate, start);  // neither cut nor climbed
    }
    ControlInput in = delayed(12);
    in.has_rates = true;
    in.rate_window_ns = 300 * kMs;
    in.sent_rate = start;
    in.delivered_rate = start;
    const ControlOutput out = c.tick(now, in);
    CHECK(out.event == ControlEvent::kCutDelay);
    CHECK(out.state == ControlState::kStartup);  // all of it got through: not its queue

    // A delay far over the threshold is not waited out...
    RateController big{ControllerConfig{}};
    CHECK(big.tick(0, delayed(40)).event == ControlEvent::kCutDelay);
    // ...nor is one after the first second.
    RateController late{ControllerConfig{}};
    now = 0;
    run(late, &now, 1 * kSec, calm());
    CHECK(late.tick(now, delayed(12)).event == ControlEvent::kCutDelay);
}

// Two cuts for one queue: the limit is where the trouble first appeared.
void test_second_cut_for_the_same_queue_keeps_the_limit() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 2 * kSec, calm());
    const double limit = static_cast<double>(c.rate());
    run(c, &now, 600 * kMs, delayed(40));  // cuts at 0 and 500 ms, no calm reading between
    CHECK(near(static_cast<double>(c.rate()), 0.85 * 0.85 * limit, 0.001));
    // Back at the old limit (and 1% past it, testing) within five seconds.
    const uint64_t second_cut = now - 100 * kMs;
    run(c, &now, second_cut + 5 * kSec + kTick - now, delayed(8));
    CHECK(near(static_cast<double>(c.rate()), 1.01 * limit, 0.002));
}

// A limit learned while someone else's queue made the path look longer is
// dropped when that queue goes: the rate doubles again from where it is,
// instead of walking back up to the old limit first.
void test_limit_is_dropped_when_the_path_gets_shorter() {
    for (const double budgets : {1.0, 0.0}) {
        ControllerConfig cfg;
        cfg.shorter_path_budgets = budgets;
        RateController c{cfg};
        uint64_t now = 0;
        ControlInput in = calm();
        in.base_rtt_ns = 190 * kMs;
        run(c, &now, 2 * kSec, in);
        ControlInput high = delayed(40);
        high.base_rtt_ns = 190 * kMs;
        c.tick(now, high);
        now += kTick;
        CHECK(c.state() == ControlState::kSteady);
        const double cut_to = static_cast<double>(c.rate());

        // Shorter by less than the budget: the estimate settling, nothing more.
        ControlInput settling = delayed(8);
        settling.base_rtt_ns = 180 * kMs;
        run(c, &now, 200 * kMs, settling);
        CHECK(c.state() == ControlState::kSteady);
        CHECK(near(static_cast<double>(c.rate()), cut_to, 0.001));

        in.base_rtt_ns = 20 * kMs;
        run(c, &now, 1 * kSec, in);
        if (budgets > 0) {
            CHECK(c.state() == ControlState::kStartup);
            CHECK(near(static_cast<double>(c.rate()), 2.0 * cut_to, 0.001));
        } else {
            CHECK(c.state() == ControlState::kSteady);
            CHECK(static_cast<double>(c.rate()) < 1.25 * cut_to);
        }
    }
}

// A calm reading between two cuts makes the second one new trouble, with a
// new, lower limit.
void test_cut_after_calm_sets_a_new_limit() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 2 * kSec, calm());
    c.tick(now, delayed(40));
    now += kTick;
    run(c, &now, 600 * kMs, delayed(8));
    const double limit = static_cast<double>(c.rate());
    c.tick(now, delayed(40));
    const uint64_t cut_at = now;
    now += kTick;
    run(c, &now, cut_at + 5 * kSec + kTick - now, delayed(8));
    CHECK(near(static_cast<double>(c.rate()), 1.01 * limit, 0.002));
}

// One queue is one event: while the delay stays high after a cut, the next
// cut comes no sooner than half a second later.
void test_one_cut_per_hold_period() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 2 * kSec, calm());
    int cuts = 0;
    uint64_t first = 0, second = 0;
    for (const uint64_t end = now + 900 * kMs; now < end; now += kTick) {
        if (c.tick(now, delayed(40)).event == ControlEvent::kCutDelay) {
            (cuts == 0 ? first : second) = now;
            ++cuts;
        }
    }
    CHECK_EQ(cuts, 2);
    CHECK_EQ(second - first, 500 * kMs);
}

// On a long path a cut takes longer to show, so the wait between cuts grows:
// 400 ms plus three round trips.
void test_wait_between_cuts_grows_with_the_path() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 2 * kSec, calm());
    ControlInput in = delayed(40);
    in.base_rtt_ns = 300 * kMs;
    uint64_t first = 0, second = 0;
    int cuts = 0;
    for (const uint64_t end = now + 2 * kSec; now < end; now += kTick) {
        if (c.tick(now, in).event == ControlEvent::kCutDelay) {
            (cuts == 0 ? first : second) = now;
            ++cuts;
        }
    }
    CHECK_EQ(cuts, 2);
    CHECK_EQ(second - first, 1300 * kMs);

    // A round trip of ten seconds does not mean a wait of half a minute.
    RateController far{ControllerConfig{}};
    in.base_rtt_ns = 10 * kSec;
    cuts = 0;
    for (now = 0; now < 7 * kSec; now += kTick) {
        cuts += far.tick(now, in).event == ControlEvent::kCutDelay;
    }
    CHECK_EQ(cuts, 3);  // at 0, 3 and 6 s
}

// The link slows down just after a cut. Half a second is too long to wait:
// once a full measuring window since the cut shows that far less gets through
// than is allowed, with the delay far over, the rate is cut again at once and
// what gets through becomes the limit.
void test_cut_that_was_not_enough_is_followed_at_once() {
    struct Case { const char* what; uint64_t added_ms; double through; bool loss; double urgent; bool cuts; };
    const Case cases[] = {
        {"far over, little gets through", 60, 0.6, false, 3.0, true},
        {"delay not far over", 25, 0.6, false, 3.0, false},
        {"most of it gets through", 60, 0.9, false, 3.0, false},
        {"packets being lost", 60, 0.6, true, 3.0, false},
        {"rule turned off", 60, 0.6, false, 0.0, false},
    };
    for (const Case& k : cases) {
        const int before = g_failures;
        ControllerConfig cfg;
        cfg.urgent_delay = k.urgent;
        RateController c{cfg};
        uint64_t now = 0;
        run(c, &now, 2 * kSec, calm());
        CHECK(c.tick(now, delayed(11)).event == ControlEvent::kCutDelay);
        const uint64_t cut_at = now;
        const double after_cut = static_cast<double>(c.rate());
        now += kTick;

        ControlInput in = delayed(k.added_ms);
        in.loss = k.loss;
        in.has_rates = true;
        in.rate_window_ns = 200 * kMs;
        in.sent_rate = c.rate();
        in.delivered_rate = static_cast<uint64_t>(k.through * after_cut);
        // Not before the measuring window lies wholly after the cut.
        for (; now < cut_at + 200 * kMs; now += kTick) {
            CHECK(c.tick(now, in).event == ControlEvent::kNone);
        }
        const ControlOutput out = c.tick(now, in);
        now += kTick;
        if (k.cuts) {
            CHECK(out.event == ControlEvent::kCutDelay);
            CHECK(near(static_cast<double>(c.rate()), 0.85 * 0.6 * after_cut, 0.001));
            // Only one: the next cut waits the usual half second.
            in.delivered_rate = static_cast<uint64_t>(0.6 * static_cast<double>(c.rate()));
            in.sent_rate = c.rate();
            int more = 0;
            uint64_t next = 0;
            for (const uint64_t end = now + 600 * kMs; now < end; now += kTick) {
                if (c.tick(now, in).event != ControlEvent::kNone) {
                    ++more;
                    next = now;
                }
            }
            CHECK_EQ(more, 1);
            CHECK_EQ(next, cut_at + 200 * kMs + 500 * kMs);
            // The limit is what got through, not the rate of the faster link.
            ControlInput quiet = calm();
            double top = 0;
            for (const uint64_t end = now + 3 * kSec; now < end; now += kTick) {
                top = std::max(top, static_cast<double>(c.tick(now, quiet).rate));
            }
            CHECK(top >= 0.6 * after_cut);
            CHECK(top <= 1.1 * 0.6 * after_cut);
        } else {
            CHECK(out.event == ControlEvent::kNone);
            CHECK(near(static_cast<double>(c.rate()), after_cut, 0.001));
        }
        if (g_failures != before) {
            std::fprintf(stderr, "  case: %s\n", k.what);
        }
    }
}

void test_does_not_climb_while_holding_over_threshold() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    c.tick(now, delayed(40));
    now += kTick;
    const uint64_t after_cut = c.rate();
    run(c, &now, 400 * kMs, delayed(40));
    CHECK_EQ(c.rate(), after_cut);
}

// A cut starts from what got through, not from the allowed rate.
void test_cut_starts_from_delivered_rate() {
    ControllerConfig cfg;
    cfg.start_rate = 30 * kMbit;
    {
        RateController c{cfg};
        ControlInput in = delayed(40);
        in.has_rates = true;
        in.sent_rate = 30 * kMbit;
        in.delivered_rate = 20 * kMbit;  // the link's real capacity
        in.rate_window_ns = 200 * kMs;
        CHECK(near(static_cast<double>(c.tick(0, in).rate), 0.85 * 20 * kMbit, 0.001));
    }
    {
        // A reading far below the allowed rate is not believed past one half.
        RateController c{cfg};
        ControlInput in = delayed(40);
        in.has_rates = true;
        in.delivered_rate = 1 * kMbit;
        CHECK(near(static_cast<double>(c.tick(0, in).rate), 0.85 * 15 * kMbit, 0.001));
    }
    {
        // More delivered than allowed (a burst of acknowledgements): the
        // allowed rate is the base.
        RateController c{cfg};
        ControlInput in = delayed(40);
        in.has_rates = true;
        in.delivered_rate = 90 * kMbit;
        CHECK(near(static_cast<double>(c.tick(0, in).rate), 0.85 * 30 * kMbit, 0.001));
    }
}

void test_loss_cuts_like_delay() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 2 * kSec, calm());
    const double before = static_cast<double>(c.rate());
    ControlInput in = calm();
    in.loss = true;
    ControlOutput out = c.tick(now, in);
    CHECK(out.event == ControlEvent::kCutLoss);
    CHECK(near(static_cast<double>(out.rate), 0.85 * before, 0.001));
    // Still losing 100 ms later: the hold applies to loss too.
    now += 100 * kMs;
    out = c.tick(now, in);
    CHECK(out.event == ControlEvent::kNone);
    // Loss without any delay measurement still cuts.
    now += 500 * kMs;
    ControlInput blind;
    blind.loss = true;
    CHECK(c.tick(now, blind).event == ControlEvent::kCutLoss);
}

void test_floor_and_ceiling() {
    ControllerConfig cfg;
    cfg.max_rate = 4 * kMbit;
    cfg.hold_when_crowded = false;  // yielding goes all the way down
    RateController c{cfg};
    uint64_t now = 0;
    run(c, &now, 10 * kSec, calm());
    CHECK_EQ(c.rate(), 4 * kMbit);
    run(c, &now, 60 * kSec, delayed(100));
    CHECK_EQ(c.rate(), 12'500);  // the floor: 100 kbit/s
}

void test_start_rate_respects_ceiling_and_floor() {
    ControllerConfig cfg;
    cfg.max_rate = 50'000;  // 400 kbit/s, below the default start
    CHECK_EQ(RateController{cfg}.rate(), 50'000);
    cfg.max_rate = 5'000;   // below the default floor too: the ceiling wins
    CHECK_EQ(RateController{cfg}.rate(), 5'000);
    ControllerConfig low;
    low.start_rate = 10;    // below the floor
    CHECK_EQ(RateController{low}.rate(), 12'500);
}

// ---------------------------------------------------------------------------
// No measurement.

void test_never_measured_never_climbs_then_backs_off() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    ControlOutput out = run(c, &now, 2 * kSec, ControlInput{});
    CHECK_EQ(c.rate(), 1 * kMbit);
    CHECK(out.frozen);
    // From three seconds on: one cut a second.
    int backoffs = 0;
    for (const uint64_t end = 6 * kSec + kTick; now < end; now += kTick) {
        if (c.tick(now, ControlInput{}).event == ControlEvent::kBackoff) {
            ++backoffs;
        }
    }
    CHECK_EQ(backoffs, 4);  // at 3, 4, 5 and 6 s
    CHECK(near(static_cast<double>(c.rate()), 1 * kMbit * std::pow(0.85, 4.0), 0.001));
}

void test_silence_freezes_then_backs_off_then_recovers() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 2 * kSec, calm());
    // Under a second of silence: still climbing on the last good reading.
    const uint64_t at_silence = c.rate();
    ControlOutput out = run(c, &now, 900 * kMs, ControlInput{});
    CHECK(c.rate() > at_silence);
    CHECK(!out.frozen);
    // From one second: frozen.
    run(c, &now, 200 * kMs, ControlInput{});
    const uint64_t frozen_at = c.rate();
    out = run(c, &now, 1500 * kMs, ControlInput{});
    CHECK(out.frozen);
    CHECK_EQ(c.rate(), frozen_at);
    // From three seconds: cutting.
    out = run(c, &now, 1 * kSec, ControlInput{});
    CHECK(c.rate() < frozen_at);
    CHECK(c.state() == ControlState::kSteady);
    // The measurement returns: back to the rate from before the silence (and
    // a little past it, testing).
    const uint64_t low = c.rate();
    uint64_t took = 0;
    for (; c.rate() < frozen_at && took < 10 * kSec; took += kTick, now += kTick) {
        c.tick(now, calm());
    }
    CHECK(low < frozen_at);
    CHECK(took <= 3 * kSec);
    CHECK(c.rate() <= static_cast<uint64_t>(1.03 * static_cast<double>(frozen_at)));
    CHECK(c.state() == ControlState::kSteady);
}

// The last reading was over the threshold and then the signal went quiet:
// climbing on a stale "over" would be reckless.
void test_silence_after_high_reading_does_not_climb() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    c.tick(now, delayed(40));
    now += kTick;
    const uint64_t after_cut = c.rate();
    const ControlOutput out = run(c, &now, 800 * kMs, ControlInput{});
    CHECK_EQ(c.rate(), after_cut);
    CHECK(out.frozen);
}

// ---------------------------------------------------------------------------
// A sender that is not keeping up.

void test_does_not_climb_when_sender_is_not_keeping_up() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    ControlInput in = calm();
    in.has_rates = true;
    in.rate_window_ns = 200 * kMs;
    in.sent_rate = kMbit / 2;  // half of what is allowed
    in.delivered_rate = kMbit / 2;
    const ControlOutput out = run(c, &now, 2 * kSec, in);
    CHECK_EQ(c.rate(), 1 * kMbit);
    CHECK(out.limited);
}

// While climbing, "keeping up" is judged against the rate at the start of the
// measuring window, which a sender on schedule always beats.
void test_keeping_up_is_judged_against_the_window_start() {
    RateController c{ControllerConfig{}};
    std::vector<double> allowed;  // rate in force during each tick
    uint64_t now = 0;
    bool limited = false;
    for (; now < 4 * kSec; now += kTick) {
        ControlInput in = calm();
        const size_t window_ticks = 10;  // 200 ms
        if (allowed.size() >= window_ticks) {
            double sum = 0;
            for (size_t i = allowed.size() - window_ticks; i < allowed.size(); ++i) {
                sum += allowed[i];
            }
            in.has_rates = true;
            in.rate_window_ns = window_ticks * kTick;
            // The pacer delivers a little under its rate (97% here).
            in.sent_rate = static_cast<uint64_t>(0.97 * sum / window_ticks);
            in.delivered_rate = in.sent_rate;
        }
        const ControlOutput out = c.tick(now, in);
        limited = limited || out.limited;
        allowed.push_back(static_cast<double>(out.rate));
    }
    CHECK(!limited);
    // 200 ticks are 199 steps of 20 ms: 3.98 s of doubling.
    CHECK(near(static_cast<double>(c.rate()), 1 * kMbit * std::exp2(3.98), 0.001));
}

// After a cut the sender's recent average is still above the new, lower rate;
// it must not be mistaken for "not keeping up" against the old one.
void test_cut_does_not_look_like_falling_behind() {
    ControllerConfig cfg;
    cfg.start_rate = 20 * kMbit;
    RateController c{cfg};
    uint64_t now = 0;
    ControlInput high = delayed(40);
    high.has_rates = true;
    high.rate_window_ns = 200 * kMs;
    high.sent_rate = 20 * kMbit;
    high.delivered_rate = 10 * kMbit;
    c.tick(now, high);  // cut to 8.5 Mbit/s
    now += kTick;
    const uint64_t after_cut = c.rate();
    ControlInput in = calm();
    in.has_rates = true;
    in.rate_window_ns = 200 * kMs;
    in.sent_rate = after_cut;  // on schedule at the new rate
    in.delivered_rate = after_cut;
    const ControlOutput out = run(c, &now, 300 * kMs, in);
    CHECK(!out.limited);
    CHECK(c.rate() > after_cut);
}

// ---------------------------------------------------------------------------
// Awkward inputs.

void test_time_gaps_and_reversals_are_harmless() {
    RateController c{ControllerConfig{}};
    c.tick(1000 * kSec, calm());
    // A stall of ten minutes counts as one 100 ms step, not ten minutes of doubling.
    const ControlOutput out = c.tick(1600 * kSec, calm());
    CHECK(near(static_cast<double>(out.rate), 1 * kMbit * std::exp2(0.1), 0.001));
    // Time going backwards changes nothing.
    const uint64_t before = c.rate();
    CHECK_EQ(c.tick(5 * kSec, calm()).rate, before);
}

void test_extreme_config_is_made_sane() {
    ControllerConfig cfg;
    cfg.budget_ns = UINT64_MAX;
    cfg.start_rate = UINT64_MAX;
    cfg.min_rate = UINT64_MAX;
    cfg.max_rate = UINT64_MAX;
    cfg.decrease = std::nan("");
    cfg.calm_fraction = -5;
    cfg.least_cut = std::nan("");
    cfg.drain_gain = -1;
    cfg.climb_rate = std::nan("");
    cfg.min_return_ns = 0;
    cfg.max_return_ns = 0;
    cfg.test_first = 0;
    cfg.test_stop = -3;
    cfg.test_sent_fraction = std::nan("");
    cfg.resume_from = -4;
    cfg.early_limit = std::nan("");
    cfg.sit_out_steps = -2;
    cfg.resume_fraction = std::nan("");
    cfg.resume_keep = 0;
    cfg.drain_packets = -1;
    cfg.proved_trust_fraction = 7;
    cfg.startup_stay_fraction = std::nan("");
    cfg.shorter_path_budgets = -1;
    cfg.urgent_delay = std::nan("");
    cfg.urgent_fraction = 9;
    cfg.drain_wait_ns = UINT64_MAX;
    cfg.stuck_cuts = 0;
    cfg.steady_for_ns = 0;
    cfg.max_hold_ns = 0;
    cfg.threshold_fraction = 0;
    cfg.startup_doubling_ns = 0;
    cfg.max_step_ns = 0;
    RateController c{cfg};
    uint64_t now = 0;
    ControlInput in = delayed(1);
    in.added_ns = UINT64_MAX;
    in.has_rates = true;
    in.sent_rate = UINT64_MAX;
    in.delivered_rate = UINT64_MAX;
    in.rate_window_ns = UINT64_MAX;
    for (int i = 0; i < 1000; ++i, now += kTick) {
        const ControlOutput out = c.tick(now, in);
        CHECK(out.rate >= 1 && out.rate <= RateController::kMaxRate);
    }
    CHECK(c.config().decrease == 0.85);
    CHECK(c.config().calm_fraction == 0.5);
    CHECK(c.config().least_cut == 0.05);
    CHECK(c.config().climb_rate == 25'000.0);
    CHECK(c.config().test_first == 0.01);
    CHECK(c.config().startup_stay_fraction == 0.90);
}

// ---------------------------------------------------------------------------
// Cuts that do not help.

// What a run of ticks did, for the tests below.
struct Tally {
    int cuts = 0;
    int rebases = 0;
    uint64_t first_rebase_ns = 0;
    bool held = false;
};

template <typename DelayAt>
Tally run_counting(RateController& c, uint64_t* now, uint64_t duration, DelayAt added_ms_at) {
    Tally t;
    for (const uint64_t end = *now + duration; *now < end; *now += kTick) {
        const ControlOutput out = c.tick(*now, delayed(added_ms_at(*now)));
        t.cuts += out.event == ControlEvent::kCutDelay;
        if (out.event == ControlEvent::kRebase && t.rebases++ == 0) {
            t.first_rebase_ns = *now;
        }
        t.held = t.held || out.state == ControlState::kHolding;
    }
    return t;
}

// A delay that jumps and then sits perfectly still however often the rate is
// cut is the path getting longer. Three seconds of that and the controller
// asks for a fresh baseline and goes back to doubling.
void test_still_delay_despite_cuts_is_a_path_change() {
    for (const bool hold : {false, true}) {
        ControllerConfig cfg;
        cfg.hold_when_crowded = hold;
        RateController c{cfg};
        uint64_t now = 0;
        run(c, &now, 4 * kSec, calm());
        const uint64_t jump = now;
        int cuts = 0, rebases = 0;
        uint64_t rebased_at = 0;
        bool held = false;
        for (; now < jump + 5 * kSec; now += kTick) {
            // Once asked, the caller measures the baseline afresh and the
            // readings are calm again.
            const ControlOutput out = c.tick(now, rebases > 0 ? calm() : delayed(30));
            cuts += out.event == ControlEvent::kCutDelay;
            held = held || out.state == ControlState::kHolding;
            if (out.event == ControlEvent::kRebase) {
                ++rebases;
                rebased_at = now;
                CHECK(out.state == ControlState::kStartup);
            }
        }
        CHECK_EQ(rebases, 1);
        // Three seconds, give or take one 100 ms slot of the delay history.
        CHECK(rebased_at >= jump + 2900 * kMs && rebased_at <= jump + 3600 * kMs);
        if (hold) {
            CHECK_EQ(cuts, 3);  // then holding: cuts were not helping
            CHECK(held);
        } else {
            CHECK(cuts >= 6 && cuts <= 7);  // yielding until the delay proved still
            CHECK(!held);
        }
        // Doubling since the rebase, from whatever the cuts had left.
        CHECK(c.state() == ControlState::kStartup);
        const double left = 16.0 * kMbit * std::pow(0.85, cuts);
        const double seconds = static_cast<double>(now - kTick - rebased_at) / 1e9;
        CHECK(near(static_cast<double>(c.rate()), left * std::exp2(seconds), 0.02));
    }
}

// A delay that stays high but keeps moving is someone else's queue. Asked to
// yield, the controller keeps cutting, all the way to the floor.
void test_moving_delay_despite_cuts_yields_when_asked() {
    ControllerConfig cfg;
    cfg.hold_when_crowded = false;
    RateController c{cfg};
    uint64_t now = 0;
    run(c, &now, 4 * kSec, calm());
    const Tally t = run_counting(c, &now, 40 * kSec, [](uint64_t at) {
        return 60 + (at / (200 * kMs)) % 10 * 8;  // 60..132 ms sawtooth, 2 s long
    });
    CHECK_EQ(t.rebases, 0);
    CHECK(!t.held);
    CHECK(t.cuts > 30);
    CHECK_EQ(c.rate(), 12'500);
}

// By default it stops cutting once cuts have stopped helping and keeps its
// rate until the delay drops; then it finds its rate again.
void test_moving_delay_despite_cuts_holds_by_default() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 4 * kSec, calm());
    const double before = static_cast<double>(c.rate());
    const Tally t = run_counting(c, &now, 40 * kSec, [](uint64_t at) {
        return 60 + (at / (200 * kMs)) % 10 * 8;
    });
    CHECK_EQ(t.rebases, 0);
    CHECK_EQ(t.cuts, 3);
    CHECK(c.state() == ControlState::kHolding);
    CHECK(near(static_cast<double>(c.rate()), before * 0.85 * 0.85 * 0.85, 0.001));
    // The delay drops: whoever filled the queue has stopped.
    const uint64_t held = c.rate();
    run(c, &now, 1 * kSec, calm());
    CHECK(c.state() == ControlState::kStartup);
    CHECK(near(static_cast<double>(c.rate()), 2.0 * static_cast<double>(held), 0.03));
}

// A queue of one's own that each cut shrinks is neither: every cut helps.
void test_cuts_that_help_are_never_mistaken() {
    RateController c{ControllerConfig{}};
    uint64_t now = 0;
    run(c, &now, 4 * kSec, calm());
    const uint64_t from = now;
    const Tally t = run_counting(c, &now, 6 * kSec, [from](uint64_t at) {
        return uint64_t{400} >> ((at - from) / (500 * kMs));  // halves every half second
    });
    CHECK_EQ(t.rebases, 0);
    CHECK(!t.held);
    CHECK(t.cuts >= 5);
}

// ---------------------------------------------------------------------------
// The whole loop against a model link.
//
// One sender, a link of fixed capacity, and a queue measured as drain time.
// Echo probes leave every 50 ms and come back after the path plus the queue;
// the real DelayEstimator turns them into the controller's input.

struct LinkRun {
    double goodput = 0;           // share of capacity delivered, whole run
    double steady_goodput = 0;    // the same after `warmup`
    double p95_ms = 0;            // queueing delay, whole run
    double steady_p95_ms = 0;
    double steady_max_ms = 0;
    double max_ms = 0;
    int cuts = 0;
    int rebases = 0;
    bool held = false;
    uint64_t least_cut_gap_ns = UINT64_MAX;
    uint64_t final_rate = 0;
    // Seconds from `mark_ns` until the allowed rate was back at 80% of the
    // link; negative if it never was.
    double back_s = -1;
    // Share of the link this sender got while the other upload was running
    // (from two seconds in).
    double share_during = 0;
    // From `mark_ns` on: the worst queueing delay, and for how long it was
    // over 50 ms.
    double worst_after_mark_ms = 0;
    double long_wait_s = 0;
};

struct LinkModel {
    double capacity;                 // bytes/s
    uint64_t base_rtt_ns = 20 * kMs;
    double queue_limit_s = 0.200;    // at `capacity`; the queue holds bytes
    uint64_t duration_ns = 60 * kSec;
    uint64_t warmup_ns = 15 * kSec;
    // If set, the capacity changes to this at `change_at_ns`, and back at
    // `restore_at_ns` if that is set.
    double capacity_after = 0;
    uint64_t change_at_ns = 0;
    uint64_t restore_at_ns = 0;
    // Another upload that takes whatever it can between these two moments:
    // it speeds up until the queue overflows, backs off, and repeats.
    uint64_t other_from_ns = 0;
    uint64_t other_until_ns = 0;
    // The path gets this much longer (or, if negative, shorter) at `longer_at_ns`.
    int64_t longer_by_ns = 0;
    uint64_t longer_at_ns = 0;
    // Every probe's round trip gets a random extra of up to this much.
    uint64_t jitter_ns = 0;
    // Where `back_s` is measured from.
    uint64_t mark_ns = 0;
};

double percentile(std::vector<double> values, double p) {
    if (values.empty()) {
        return 0;
    }
    std::sort(values.begin(), values.end());
    return values[std::min(values.size() - 1, static_cast<size_t>(p * values.size()))];
}

LinkRun drive(const LinkModel& link, const ControllerConfig& cfg) {
    constexpr uint64_t kStep = 1 * kMs;
    constexpr uint64_t kProbeEvery = 20 * kMs;
    constexpr uint64_t kWindow = 200 * kMs;

    RateController control{cfg};
    DelayEstimator probes(0, 200 * kMs);

    struct Flight { uint64_t arrives; uint64_t rtt; };
    std::vector<Flight> in_flight;  // jitter lets probes overtake one another
    struct Count { uint64_t at; double sent; double delivered; };
    std::deque<Count> counts;

    LinkRun result;
    double rate = static_cast<double>(control.rate());
    const double queue_limit = link.queue_limit_s * link.capacity;  // bytes
    double queue = 0, sent = 0, delivered = 0, steady_delivered = 0, steady_capacity = 0;
    double total_capacity = 0, during_delivered = 0, during_capacity = 0;
    double other = 0;
    bool other_lost = false;
    uint64_t other_last_loss = 0;
    uint64_t random = 0x9E3779B97F4A7C15ULL;
    std::vector<double> delays, steady_delays;
    uint64_t last_cut = 0;
    bool any_cut = false;

    for (uint64_t now = 0; now < link.duration_ns; now += kStep) {
        const double dt = static_cast<double>(kStep) / 1e9;
        const bool changed = link.capacity_after > 0 && now >= link.change_at_ns &&
                             (link.restore_at_ns == 0 || now < link.restore_at_ns);
        const double capacity = changed ? link.capacity_after : link.capacity;
        const uint64_t path = static_cast<uint64_t>(
            static_cast<int64_t>(link.base_rtt_ns) +
            (link.longer_by_ns != 0 && now >= link.longer_at_ns ? link.longer_by_ns : 0));

        if (now >= link.other_from_ns && now < link.other_until_ns) {
            if (!other_lost) {
                other = std::max(other, 1.0 * kMbit) * std::exp2(dt / 0.1);
            } else {
                other += 2.0 * kMbit * dt;
            }
        } else {
            other = 0;
            other_lost = false;
        }

        if (now % kProbeEvery == 0) {
            uint64_t rtt = path + static_cast<uint64_t>(queue / capacity * 1e9);
            if (link.jitter_ns != 0) {
                random = random * 6364136223846793005ULL + 1442695040888963407ULL;
                rtt += (random >> 33) % link.jitter_ns;
            }
            in_flight.push_back({now + rtt, rtt});
        }
        for (size_t i = 0; i < in_flight.size();) {
            if (in_flight[i].arrives <= now) {
                probes.on_sample(now, in_flight[i].rtt);
                in_flight[i] = in_flight.back();
                in_flight.pop_back();
            } else {
                ++i;
            }
        }

        if (now % kTick == 0) {
            counts.push_back({now, sent, delivered});
            while (counts.size() > 1 && counts[1].at + kWindow <= now) {
                counts.pop_front();
            }
            ControlInput in;
            const netload::DelayEstimate e = probes.estimate(now);
            in.has_delay = e.has_baseline && e.has_current;
            in.added_ns = e.added_ns;
            in.base_rtt_ns = e.has_baseline ? e.baseline_ns : 0;
            if (now - counts.front().at >= kWindow) {
                const double span = static_cast<double>(now - counts.front().at) / 1e9;
                in.has_rates = true;
                in.rate_window_ns = now - counts.front().at;
                in.sent_rate = static_cast<uint64_t>((sent - counts.front().sent) / span);
                in.delivered_rate = static_cast<uint64_t>((delivered - counts.front().delivered) / span);
            }
            const ControlOutput out = control.tick(now, in);
            rate = static_cast<double>(out.rate);
            result.held = result.held || out.state == ControlState::kHolding;
            if (out.event == ControlEvent::kRebase) {
                probes.rebase(now);
                ++result.rebases;
            } else if (out.event != ControlEvent::kNone) {
                if (any_cut) {
                    result.least_cut_gap_ns = std::min(result.least_cut_gap_ns, now - last_cut);
                }
                any_cut = true;
                last_cut = now;
                ++result.cuts;
            }
            if (result.back_s < 0 && link.mark_ns != 0 && now >= link.mark_ns &&
                rate >= 0.8 * link.capacity) {
                result.back_s = static_cast<double>(now - link.mark_ns) / 1e9;
            }
        }

        const double offered = rate + other;
        const double grown = queue + (offered - capacity) * dt;
        const bool busy = queue > 0 || offered > capacity;
        const double through = busy ? capacity * rate / offered : rate;
        if (grown > queue_limit && other > 0 && now - other_last_loss >= 300 * kMs) {
            other *= 0.7;  // the other upload loses a packet and backs off
            other_lost = true;
            other_last_loss = now;
        }
        queue = std::min(std::max(grown, 0.0), queue_limit);
        sent += rate * dt;
        delivered += through * dt;
        total_capacity += capacity * dt;
        const double delay_ms = queue / capacity * 1e3;
        delays.push_back(delay_ms);
        if (link.mark_ns != 0 && now >= link.mark_ns) {
            result.worst_after_mark_ms = std::max(result.worst_after_mark_ms, delay_ms);
            result.long_wait_s += delay_ms > 50.0 ? dt : 0.0;
        }
        if (now >= link.warmup_ns) {
            steady_delivered += through * dt;
            steady_capacity += capacity * dt;
            steady_delays.push_back(delay_ms);
        }
        if (now >= link.other_from_ns + 2 * kSec && now < link.other_until_ns) {
            during_delivered += through * dt;
            during_capacity += capacity * dt;
        }
    }

    result.goodput = delivered / total_capacity;
    result.steady_goodput = steady_capacity > 0 ? steady_delivered / steady_capacity : 0;
    result.share_during = during_capacity > 0 ? during_delivered / during_capacity : 0;
    result.p95_ms = percentile(delays, 0.95);
    result.max_ms = percentile(delays, 1.0);
    result.steady_p95_ms = percentile(steady_delays, 0.95);
    result.steady_max_ms = percentile(steady_delays, 1.0);
    result.final_rate = control.rate();
    return result;
}

// Prints a failing scenario's numbers: the checks alone do not say by how much.
void explain(int failures_before, const char* what, const LinkRun& r) {
    if (g_failures != failures_before) {
        std::fprintf(stderr,
                     "  %s: goodput %.3f (steady %.3f), p95 %.1f ms (steady %.1f, max %.1f), "
                     "%d cuts, %d rebases, back after %.1f s, share %.3f\n",
                     what, r.goodput, r.steady_goodput, r.p95_ms, r.steady_p95_ms, r.steady_max_ms,
                     r.cuts, r.rebases, r.back_s, r.share_during);
    }
}

// The targets on the bench's link: at least 80% of capacity, at most 30 ms of
// added delay at p95, over the whole run including startup.
void test_meets_targets_on_the_bench_link() {
    const int before = g_failures;
    const LinkRun r = drive(LinkModel{20.0 * kMbit}, ControllerConfig{});
    CHECK(r.goodput >= 0.90);
    CHECK(r.p95_ms <= 15.0);
    CHECK(r.max_ms <= 80.0);         // the one startup overshoot
    CHECK(r.steady_max_ms <= 25.0);  // peaks stay near the budget afterwards
    CHECK(r.cuts >= 10 && r.cuts <= 40);  // small cuts, often
    CHECK(r.least_cut_gap_ns >= 500 * kMs);
    CHECK_EQ(r.rebases, 0);
    explain(before, "bench link", r);
}

// Nothing is tuned to one speed.
// The link halves, at eighty different moments across the sawtooth, so that
// some land just after a cut. The queue must never fill (400 ms here, where
// packets would be dropped), which without the urgent cut it does.
void test_link_that_slows_right_after_a_cut() {
    for (const double urgent : {3.0, 0.0}) {
        const int before = g_failures;
        double worst = 0, longest = 0;
        for (uint64_t at = 20 * kSec; at < 24 * kSec; at += 50 * kMs) {
            LinkModel link{20.0 * kMbit};
            link.capacity_after = 10.0 * kMbit;
            link.change_at_ns = at;
            link.mark_ns = at;
            link.duration_ns = at + 10 * kSec;
            ControllerConfig cfg;
            cfg.urgent_delay = urgent;
            const LinkRun r = drive(link, cfg);
            worst = std::max(worst, r.worst_after_mark_ms);
            longest = std::max(longest, r.long_wait_s);
        }
        if (urgent > 0) {
            CHECK(worst <= 280.0);
            CHECK(longest <= 1.8);
        } else {
            CHECK(worst >= 399.0);
            CHECK(longest >= 1.9);
        }
        if (g_failures != before) {
            std::fprintf(stderr, "  link slows after a cut, urgent %.0f: worst %.0f ms, longest %.2f s\n",
                         urgent, worst, longest);
        }
    }
}

void test_holds_across_link_speeds() {
    for (const double mbit : {0.5, 2.0, 5.0, 50.0, 100.0, 1000.0}) {
        LinkModel link{mbit * kMbit};
        link.duration_ns = 90 * kSec;
        link.warmup_ns = 20 * kSec;
        const LinkRun r = drive(link, ControllerConfig{});
        const int before = g_failures;
        CHECK(r.steady_goodput >= 0.90);
        CHECK(r.steady_p95_ms <= 15.0);
        CHECK(r.steady_max_ms <= 25.0);
        CHECK_EQ(r.rebases, 0);
        if (g_failures != before) {
            std::fprintf(stderr, "  at %g Mbit/s:\n", mbit);
            explain(before, "speed", r);
        }
    }
}

void test_longer_path_still_holds() {
    for (const uint64_t rtt_ms : {100, 300}) {
        const int before = g_failures;
        LinkModel link{20.0 * kMbit};
        link.base_rtt_ns = rtt_ms * kMs;
        const LinkRun r = drive(link, ControllerConfig{});
        CHECK(r.goodput >= 0.85);
        CHECK(r.steady_p95_ms <= 20.0);
        CHECK_EQ(r.rebases, 0);
        explain(before, rtt_ms == 100 ? "100 ms path" : "300 ms path", r);
    }
}

// The link loses half its capacity mid-transfer: the controller follows it
// down within a few seconds and the delay comes back under the limit.
void test_follows_a_capacity_drop() {
    const int before = g_failures;
    LinkModel link{20.0 * kMbit};
    link.capacity_after = 10.0 * kMbit;
    link.change_at_ns = 30 * kSec;
    link.warmup_ns = 35 * kSec;  // judge from five seconds after the drop
    const LinkRun r = drive(link, ControllerConfig{});
    CHECK(r.steady_goodput >= 0.90);
    CHECK(r.steady_p95_ms <= 15.0);
    CHECK(r.final_rate <= static_cast<uint64_t>(11.5 * kMbit));
    CHECK_EQ(r.rebases, 0);
    explain(before, "capacity drop", r);
}

// The link halves for twenty seconds and comes back: within five seconds of
// that the rate is back at 80% of the full link. (M4 took twenty, M5 nine.)
void test_recovers_when_capacity_returns() {
    for (const uint64_t shift_ms : {0, 1300, 2600, 3900}) {  // wherever in the sawtooth it lands
        const int before = g_failures;
        LinkModel link{20.0 * kMbit};
        link.duration_ns = 70 * kSec;
        link.capacity_after = 10.0 * kMbit;
        link.change_at_ns = 20 * kSec + shift_ms * kMs;
        link.restore_at_ns = 40 * kSec + shift_ms * kMs;
        link.mark_ns = link.restore_at_ns;
        link.warmup_ns = link.restore_at_ns + 12 * kSec;
        const LinkRun r = drive(link, ControllerConfig{});
        CHECK(r.back_s >= 0 && r.back_s <= 5.0);
        CHECK(r.goodput >= 0.85);
        CHECK(r.steady_p95_ms <= 15.0);
        CHECK_EQ(r.rebases, 0);
        explain(before, "capacity returns", r);
    }
}

// The link doubles: testing the old limit finds nothing in the way, so the
// rate goes back to doubling and the new capacity is found in seconds.
void test_follows_a_capacity_rise() {
    const int before = g_failures;
    LinkModel link{10.0 * kMbit};
    link.capacity_after = 20.0 * kMbit;
    link.change_at_ns = 20 * kSec;
    link.duration_ns = 90 * kSec;
    link.warmup_ns = 40 * kSec;
    const LinkRun r = drive(link, ControllerConfig{});
    CHECK(r.steady_goodput >= 0.90);
    CHECK(r.steady_p95_ms <= 15.0);
    explain(before, "capacity rise", r);
}

void test_ceiling_below_capacity_means_no_queue() {
    ControllerConfig cfg;
    cfg.max_rate = 10 * kMbit;
    const LinkRun r = drive(LinkModel{20.0 * kMbit}, cfg);
    CHECK_EQ(r.cuts, 0);
    CHECK(r.max_ms == 0.0);
    CHECK_EQ(r.final_rate, 10 * kMbit);
}

// Another upload fills the queue for twenty seconds. Holding (the default)
// keeps a real share and is back within five seconds of it stopping;
// yielding leaves it nearly the whole link and is back within twenty.
// (The model's other upload takes its share of the link instantly, so its
// arrival looks like a link that shrank and draws one urgent cut, which a
// real competitor on the bench does not unless a cut had just happened:
// holding keeps 10% to 30% here against 38% to 47% measured.)
void test_competing_upload() {
    for (const bool hold : {false, true}) {
        for (const uint64_t shift_ms : {0, 1300, 2600}) {
            const int before = g_failures;
            LinkModel link{20.0 * kMbit};
            link.duration_ns = 100 * kSec;
            link.other_from_ns = 20 * kSec + shift_ms * kMs;
            link.other_until_ns = 40 * kSec + shift_ms * kMs;
            link.mark_ns = link.other_until_ns;
            link.warmup_ns = link.other_until_ns + 20 * kSec;
            ControllerConfig cfg;
            cfg.hold_when_crowded = hold;
            const LinkRun r = drive(link, cfg);
            if (hold) {
                CHECK(r.held);
                CHECK(r.share_during >= 0.09);
                CHECK(r.back_s >= 0 && r.back_s <= 5.0);
            } else {
                CHECK(!r.held);
                CHECK(r.share_during <= 0.09);
                CHECK(r.back_s >= 0 && r.back_s <= 20.0);
            }
            CHECK(r.steady_goodput >= 0.90);  // once it has gone
            CHECK(r.steady_p95_ms <= 15.0);
            CHECK_EQ(r.rebases, 0);           // a moving queue is not a longer path
            explain(before, hold ? "competing upload, hold" : "competing upload, yield", r);
        }
    }
}

// The path gets 30 ms longer mid-transfer. That is not a queue: within ten
// seconds the baseline has been measured afresh and the rate is back. (M4
// stayed at the floor until the old baseline aged out a minute later.)
void test_path_gets_longer() {
    for (const bool hold : {false, true}) {
        for (const uint64_t shift_ms : {0, 1300, 2600}) {
            const int before = g_failures;
            LinkModel link{20.0 * kMbit};
            link.duration_ns = 80 * kSec;
            link.longer_by_ns = 30 * kMs;
            link.longer_at_ns = 20 * kSec + shift_ms * kMs;
            link.mark_ns = link.longer_at_ns + 1 * kSec;  // after the first cuts
            link.warmup_ns = link.longer_at_ns + 10 * kSec;
            ControllerConfig cfg;
            cfg.hold_when_crowded = hold;
            const LinkRun r = drive(link, cfg);
            CHECK_EQ(r.rebases, 1);
            CHECK(r.back_s >= 0 && r.back_s <= 9.0);
            CHECK(r.goodput >= 0.85);
            CHECK(r.steady_goodput >= 0.90);
            CHECK(r.steady_p95_ms <= 15.0);
            explain(before, hold ? "longer path, hold" : "longer path, yield", r);
        }
    }
}

// The path getting shorter needs nothing special: the baseline is a minimum.
void test_path_gets_shorter() {
    const int before = g_failures;
    LinkModel link{20.0 * kMbit};
    link.base_rtt_ns = 50 * kMs;
    link.longer_by_ns = -static_cast<int64_t>(30 * kMs);
    link.longer_at_ns = 20 * kSec;
    const LinkRun r = drive(link, ControllerConfig{});
    CHECK(r.goodput >= 0.88);
    CHECK(r.steady_p95_ms <= 15.0);
    CHECK_EQ(r.rebases, 0);
    explain(before, "shorter path", r);
}

// Every probe's round trip carries a random extra. At fifty probes a second
// the lowest of the ten in each window stays close to the truth.
void test_jittery_path() {
    for (const uint64_t jitter_ms : {5, 10, 20}) {
        const int before = g_failures;
        LinkModel link{20.0 * kMbit};
        link.jitter_ns = jitter_ms * kMs;
        const LinkRun r = drive(link, ControllerConfig{});
        CHECK(r.goodput >= 0.85);
        CHECK(r.p95_ms <= 15.0);
        CHECK_EQ(r.rebases, 0);
        if (g_failures != before) {
            std::fprintf(stderr, "  jitter %d ms:\n", static_cast<int>(jitter_ms));
        }
        explain(before, "jitter", r);
    }
}

// Two transfers on one link, the second starting twenty seconds after the
// first. Each has its own controller and its own probes; they see the same
// queue.
struct PairRun {
    double first_30s = 0;   // the newcomer's share of the link, its first 30 s
    double after_90s = 0;   // and from 90 s after it started
    double used = 0;        // share of the link the two used while both ran
    double p95_ms = 0;      // queueing delay from ten seconds after the join
    double join_max_ms = 0; // worst delay in the ten seconds after the join
};

PairRun drive_pair(double capacity, uint64_t join_ns, uint64_t duration_ns,
                   const ControllerConfig& cfg = ControllerConfig{}) {
    constexpr uint64_t kStep = 1 * kMs;
    constexpr uint64_t kProbeEvery = 20 * kMs;
    constexpr uint64_t kWindow = 200 * kMs;
    constexpr uint64_t kPath = 20 * kMs;

    struct Count { uint64_t at; double sent; double delivered; };
    struct Flight { uint64_t arrives; uint64_t rtt; };
    struct Flow {
        RateController control;
        DelayEstimator probes{0, 200 * kMs};
        std::deque<Flight> in_flight{};
        std::deque<Count> counts{};
        uint64_t from = 0;
        double rate = 0, sent = 0, delivered = 0;
    };
    Flow flows[2] = {Flow{RateController{cfg}}, Flow{RateController{cfg}}};
    flows[1].from = join_ns;
    for (Flow& f : flows) {
        f.rate = static_cast<double>(f.control.rate());
    }

    const double queue_limit = 0.200 * capacity;
    double queue = 0;
    double early = 0, late = 0, late_capacity = 0, both = 0, both_capacity = 0;
    std::vector<double> delays;
    PairRun result;

    for (uint64_t now = 0; now < duration_ns; now += kStep) {
        const double dt = static_cast<double>(kStep) / 1e9;
        double offered = 0;
        for (Flow& f : flows) {
            if (now < f.from) {
                continue;
            }
            const uint64_t t = now - f.from;  // each transfer has its own clock
            if (t % kProbeEvery == 0) {
                const uint64_t rtt = kPath + static_cast<uint64_t>(queue / capacity * 1e9);
                f.in_flight.push_back({now + rtt, rtt});
            }
            while (!f.in_flight.empty() && f.in_flight.front().arrives <= now) {
                f.probes.on_sample(t, f.in_flight.front().rtt);
                f.in_flight.pop_front();
            }
            if (t % kTick == 0) {
                f.counts.push_back({t, f.sent, f.delivered});
                while (f.counts.size() > 1 && f.counts[1].at + kWindow <= t) {
                    f.counts.pop_front();
                }
                ControlInput in;
                const netload::DelayEstimate e = f.probes.estimate(t);
                in.has_delay = e.has_baseline && e.has_current;
                in.added_ns = e.added_ns;
                in.base_rtt_ns = e.has_baseline ? e.baseline_ns : 0;
                if (t - f.counts.front().at >= kWindow) {
                    const double span = static_cast<double>(t - f.counts.front().at) / 1e9;
                    in.has_rates = true;
                    in.rate_window_ns = t - f.counts.front().at;
                    in.sent_rate = static_cast<uint64_t>((f.sent - f.counts.front().sent) / span);
                    in.delivered_rate =
                        static_cast<uint64_t>((f.delivered - f.counts.front().delivered) / span);
                }
                const ControlOutput out = f.control.tick(t, in);
                f.rate = static_cast<double>(out.rate);
                if (out.event == ControlEvent::kRebase) {
                    f.probes.rebase(t);
                }
            }
            offered += f.rate;
        }

        const bool busy = queue > 0 || offered > capacity;
        for (Flow& f : flows) {
            if (now < f.from) {
                continue;
            }
            const double through = busy ? capacity * f.rate / offered : f.rate;
            f.sent += f.rate * dt;
            f.delivered += through * dt;
            if (&f == &flows[1]) {
                early += now < join_ns + 30 * kSec ? through * dt : 0;
                late += now >= join_ns + 90 * kSec ? through * dt : 0;
            }
            if (now >= join_ns) {
                both += through * dt;
            }
        }
        late_capacity += now >= join_ns + 90 * kSec ? capacity * dt : 0;
        both_capacity += now >= join_ns ? capacity * dt : 0;
        queue = std::min(std::max(queue + (offered - capacity) * dt, 0.0), queue_limit);
        const double delay_ms = queue / capacity * 1e3;
        if (now >= join_ns + 10 * kSec) {
            delays.push_back(delay_ms);
        } else if (now >= join_ns) {
            result.join_max_ms = std::max(result.join_max_ms, delay_ms);
        }
    }
    result.first_30s = early / (capacity * 30.0);
    result.after_90s = late_capacity > 0 ? late / late_capacity : 0;
    result.used = both / both_capacity;
    result.p95_ms = percentile(delays, 0.95);
    return result;
}

// A second transfer gets a real share of the link from the start, and the two
// drift towards equal shares, without the pair adding more delay than one.
// (Under the M5 rules the newcomer got 6% and stayed there.)
void test_second_transfer_gets_a_share() {
    for (const uint64_t shift_ms : {0, 1300, 2600}) {
        const int before = g_failures;
        const PairRun r = drive_pair(20.0 * kMbit, 20 * kSec + shift_ms * kMs, 160 * kSec);
        CHECK(r.first_30s >= 0.25);
        CHECK(r.after_90s >= 0.35 && r.after_90s <= 0.65);
        CHECK(r.used >= 0.93);
        CHECK(r.p95_ms <= 15.0);
        if (g_failures != before) {
            std::fprintf(stderr,
                         "  second transfer (+%d ms): share %.3f in its first 30 s, %.3f after 90 s; "
                         "link used %.3f, p95 %.1f ms, worst as it joined %.1f ms\n",
                         static_cast<int>(shift_ms), r.first_30s, r.after_90s, r.used, r.p95_ms,
                         r.join_max_ms);
        }
    }
}

// The newcomer is not always still in startup when it meets the first
// transfer's queue (on the bench it often was not). The two must still drift
// together: the one with the smaller share finds that pushing past its limit
// works, and keeps its place in the test from one cut to the next.
void test_transfers_drift_towards_equal_shares() {
    ControllerConfig leaves;
    leaves.startup_stay_fraction = 2.0;  // the first cut always ends startup
    for (const double mbit : {5.0, 20.0, 100.0}) {
        const int before = g_failures;
        const PairRun r = drive_pair(mbit * kMbit, 20 * kSec, 160 * kSec, leaves);
        CHECK(r.after_90s >= 0.40 && r.after_90s <= 0.60);
        CHECK(r.used >= 0.93);
        CHECK(r.p95_ms <= 15.0);
        if (g_failures != before) {
            std::fprintf(stderr, "  drift at %g Mbit/s: %.3f then %.3f (used %.3f, p95 %.1f ms)\n",
                         mbit, r.first_30s, r.after_90s, r.used, r.p95_ms);
        }
    }
    // Without the rule that does it, the newcomer keeps its small share.
    leaves.resume_fraction = 0;
    const PairRun stuck = drive_pair(20.0 * kMbit, 20 * kSec, 160 * kSec, leaves);
    CHECK(stuck.after_90s < 0.25);
}

// ---------------------------------------------------------------------------

void test_through_c_abi() {
    nl_control_config cfg{};
    cfg.max_rate = 4 * kMbit;
    nl_control* c = nl_control_new(&cfg);
    CHECK(c != nullptr);
    if (c == nullptr) {
        return;
    }
    CHECK_EQ(nl_control_rate(c), 1 * kMbit);
    nl_control_input in{};
    nl_control_output out{};
    in.flags = NL_CONTROL_IN_HAS_DELAY;
    in.added_ns = 1 * kMs;
    for (uint64_t now = 0; now <= 1 * kSec; now += kTick) {
        nl_control_tick(c, now, &in, &out);
    }
    CHECK(near(static_cast<double>(out.rate), 2.0 * kMbit, 0.001));
    CHECK_EQ(out.state, NL_CONTROL_STARTUP);
    CHECK_EQ(out.event, NL_CONTROL_EVENT_NONE);
    CHECK_EQ(out.threshold_ns, 10 * kMs);

    in.added_ns = 30 * kMs;
    nl_control_tick(c, 1 * kSec + kTick, &in, &out);
    CHECK_EQ(out.event, NL_CONTROL_EVENT_CUT_DELAY);
    CHECK_EQ(out.state, NL_CONTROL_STEADY);

    in.flags = NL_CONTROL_IN_LOSS;
    nl_control_tick(c, 2 * kSec, &in, &out);
    CHECK_EQ(out.event, NL_CONTROL_EVENT_CUT_LOSS);

    // The path's round trip reaches the controller: at 300 ms the next cut
    // waits 1.3 s, not half a second.
    in.flags = NL_CONTROL_IN_HAS_DELAY;
    in.added_ns = 30 * kMs;
    in.base_rtt_ns = 300 * kMs;
    nl_control_tick(c, 2 * kSec + 600 * kMs, &in, &out);
    CHECK_EQ(out.event, NL_CONTROL_EVENT_NONE);
    nl_control_tick(c, 3 * kSec + 300 * kMs, &in, &out);
    CHECK_EQ(out.event, NL_CONTROL_EVENT_CUT_DELAY);
    in.base_rtt_ns = 0;

    in.flags = NL_CONTROL_IN_HAS_DELAY | NL_CONTROL_IN_HAS_RATES;
    in.added_ns = 1 * kMs;
    in.sent_rate = 1;
    in.rate_window_ns = 200 * kMs;
    nl_control_tick(c, 4 * kSec, &in, &out);
    CHECK(out.flags & NL_CONTROL_OUT_LIMITED);

    nl_control_free(c);
    nl_control_free(nullptr);  // must be harmless

    // A null config selects every default.
    nl_control* d = nl_control_new(nullptr);
    CHECK(d != nullptr);
    if (d != nullptr) {
        nl_control_input none{};
        nl_control_tick(d, 0, &none, &out);
        CHECK_EQ(out.rate, 1 * kMbit);
        CHECK(out.flags & NL_CONTROL_OUT_FROZEN);
        nl_control_free(d);
    }

    // The yield flag crosses the ABI: with it the controller never holds.
    nl_control_config yielding{};
    yielding.flags = NL_CONTROL_CFG_YIELD_WHEN_CROWDED;
    nl_control* y = nl_control_new(&yielding);
    CHECK(y != nullptr);
    if (y != nullptr) {
        nl_control_input moving{};
        moving.flags = NL_CONTROL_IN_HAS_DELAY;
        bool held = false;
        for (uint64_t now = 0; now < 10 * kSec; now += kTick) {
            moving.added_ns = (60 + (now / (200 * kMs)) % 10 * 8) * kMs;
            nl_control_tick(y, now, &moving, &out);
            held = held || out.state == NL_CONTROL_HOLDING;
        }
        CHECK(!held);
        CHECK_EQ(out.rate, 12'500);
        nl_control_free(y);
    }

    // By default: the holding state and the rebase event cross the ABI.
    nl_control_config crowded{};
    nl_control* h = nl_control_new(&crowded);
    CHECK(h != nullptr);
    if (h != nullptr) {
        nl_control_input still{};
        still.flags = NL_CONTROL_IN_HAS_DELAY;
        still.added_ns = 35 * kMs;
        bool held = false, rebased = false;
        for (uint64_t now = 0; now < 5 * kSec && !rebased; now += kTick) {
            nl_control_tick(h, now, &still, &out);
            held = held || out.state == NL_CONTROL_HOLDING;
            rebased = out.event == NL_CONTROL_EVENT_REBASE;
        }
        CHECK(held);
        CHECK(rebased);
        CHECK_EQ(out.state, NL_CONTROL_STARTUP);
        nl_control_free(h);
    }
}

}  // namespace

int main() {
    test_starts_at_start_rate_and_threshold();
    test_startup_doubles_every_second();
    test_first_cut_ends_startup_and_cuts_to_85_percent();
    test_at_threshold_is_not_over();
    test_climb_waits_for_the_drain_then_returns_to_the_limit();
    test_drain_wait_is_bounded();
    test_tests_the_limit_then_restarts_doubling();
    test_limit_test_needs_the_rate_to_be_sent();
    test_proved_rate_is_the_least_the_next_limit_can_be();
    test_test_resumes_where_pushing_was_working();
    test_fresh_queue_cut_is_sized_to_the_queue();
    test_small_transfer_returns_sooner();
    test_startup_survives_a_slight_overload();
    test_first_moments_wait_for_rates();
    test_second_cut_for_the_same_queue_keeps_the_limit();
    test_cut_after_calm_sets_a_new_limit();
    test_wait_between_cuts_grows_with_the_path();
    test_one_cut_per_hold_period();
    test_cut_that_was_not_enough_is_followed_at_once();
    test_does_not_climb_while_holding_over_threshold();
    test_cut_starts_from_delivered_rate();
    test_loss_cuts_like_delay();
    test_floor_and_ceiling();
    test_start_rate_respects_ceiling_and_floor();
    test_never_measured_never_climbs_then_backs_off();
    test_silence_freezes_then_backs_off_then_recovers();
    test_silence_after_high_reading_does_not_climb();
    test_does_not_climb_when_sender_is_not_keeping_up();
    test_keeping_up_is_judged_against_the_window_start();
    test_cut_does_not_look_like_falling_behind();
    test_time_gaps_and_reversals_are_harmless();
    test_extreme_config_is_made_sane();
    test_still_delay_despite_cuts_is_a_path_change();
    test_moving_delay_despite_cuts_yields_when_asked();
    test_moving_delay_despite_cuts_holds_by_default();
    test_cuts_that_help_are_never_mistaken();
    test_limit_is_dropped_when_the_path_gets_shorter();
    test_meets_targets_on_the_bench_link();
    test_link_that_slows_right_after_a_cut();
    test_holds_across_link_speeds();
    test_longer_path_still_holds();
    test_follows_a_capacity_drop();
    test_recovers_when_capacity_returns();
    test_follows_a_capacity_rise();
    test_competing_upload();
    test_path_gets_longer();
    test_path_gets_shorter();
    test_jittery_path();
    test_ceiling_below_capacity_means_no_queue();
    test_second_transfer_gets_a_share();
    test_transfers_drift_towards_equal_shares();
    test_through_c_abi();
    return finish("rate_controller_test");
}
