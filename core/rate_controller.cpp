#include "rate_controller.hpp"

#include <algorithm>
#include <cmath>

namespace netload {

namespace {

constexpr uint64_t kMinBudgetNs = 100'000;            // 0.1 ms
constexpr uint64_t kMaxBudgetNs = 10'000'000'000ULL;  // 10 s
constexpr uint64_t kMaxIntervalNs = 3'600'000'000'000ULL;  // 1 hour

// A value that is not a number, or outside [lo, hi], becomes `fallback`.
double within(double value, double lo, double hi, double fallback) {
    return (value >= lo && value <= hi) ? value : fallback;
}

uint64_t within(uint64_t value, uint64_t lo, uint64_t hi) {
    return std::min(std::max(value, lo), hi);
}

uint32_t within(uint32_t value, uint32_t lo, uint32_t hi) {
    return std::min(std::max(value, lo), hi);
}

}  // namespace

RateController::RateController(const ControllerConfig& config) : cfg_(config) {
    const ControllerConfig defaults;

    cfg_.budget_ns = within(cfg_.budget_ns == 0 ? kDefaultBudgetNs : cfg_.budget_ns,
                            kMinBudgetNs, kMaxBudgetNs);
    cfg_.min_rate = within(cfg_.min_rate == 0 ? kDefaultMinRate : cfg_.min_rate, 1, kMaxRate);
    if (cfg_.max_rate != 0) {
        cfg_.max_rate = std::min(cfg_.max_rate, kMaxRate);
        // A ceiling below the floor wins: the user asked for no more than that.
        cfg_.min_rate = std::min(cfg_.min_rate, cfg_.max_rate);
    }
    const uint64_t top = cfg_.max_rate != 0 ? cfg_.max_rate : kMaxRate;
    cfg_.start_rate = within(cfg_.start_rate == 0 ? kDefaultStartRate : cfg_.start_rate,
                             cfg_.min_rate, top);

    cfg_.threshold_fraction = within(cfg_.threshold_fraction, 0.01, 1.0, defaults.threshold_fraction);
    cfg_.decrease = within(cfg_.decrease, 0.1, 0.99, defaults.decrease);
    cfg_.calm_fraction = within(cfg_.calm_fraction, 0.0, 1.0, defaults.calm_fraction);
    cfg_.helping_fraction = within(cfg_.helping_fraction, 0.0, 1.0, defaults.helping_fraction);
    cfg_.hold_round_trips = within(cfg_.hold_round_trips, 0.0, 100.0, defaults.hold_round_trips);
    cfg_.hold_base_ns = std::min(cfg_.hold_base_ns, kMaxIntervalNs);
    cfg_.max_hold_ns = within(cfg_.max_hold_ns, cfg_.hold_ns, kMaxIntervalNs);
    cfg_.least_cut = std::min(within(cfg_.least_cut, 0.001, 1.0, defaults.least_cut),
                              1.0 - cfg_.decrease);
    cfg_.drain_gain = within(cfg_.drain_gain, 0.0, 100.0, defaults.drain_gain);
    cfg_.drain_packets = within(cfg_.drain_packets, 0.0, 100.0, defaults.drain_packets);
    cfg_.drain_wait_ns = std::min(cfg_.drain_wait_ns, kMaxIntervalNs);
    cfg_.climb_rate = within(cfg_.climb_rate, 1e-3, 1e15, defaults.climb_rate);
    cfg_.min_return_ns = within(cfg_.min_return_ns, 1'000'000, kMaxIntervalNs);
    cfg_.max_return_ns = within(cfg_.max_return_ns, cfg_.min_return_ns, kMaxIntervalNs);
    cfg_.test_first = within(cfg_.test_first, 1e-4, 1.0, defaults.test_first);
    cfg_.test_stop = within(cfg_.test_stop, cfg_.test_first, 100.0, defaults.test_stop);
    cfg_.sit_out_one_in = within(cfg_.sit_out_one_in, 0u, 1u << 20);
    cfg_.sit_out_steps = within(cfg_.sit_out_steps, 0.0, 100.0, defaults.sit_out_steps);
    cfg_.early_ns = within(cfg_.early_ns, 0, kMaxIntervalNs);
    cfg_.early_limit = within(cfg_.early_limit, 0.0, 1e6, defaults.early_limit);
    cfg_.resume_from = within(cfg_.resume_from, 0.0, 100.0, defaults.resume_from);
    cfg_.resume_fraction = within(cfg_.resume_fraction, 0.0, 100.0, defaults.resume_fraction);
    cfg_.resume_keep = within(cfg_.resume_keep, 1e-6, 4.0, defaults.resume_keep);
    cfg_.test_sent_fraction = within(cfg_.test_sent_fraction, 0.0, 1.0, defaults.test_sent_fraction);
    cfg_.proved_trust_fraction =
        within(cfg_.proved_trust_fraction, 0.0, 1.0, defaults.proved_trust_fraction);
    cfg_.startup_stay_fraction =
        within(cfg_.startup_stay_fraction, 0.0, 10.0, defaults.startup_stay_fraction);
    cfg_.shorter_path_budgets =
        within(cfg_.shorter_path_budgets, 0.0, 1e6, defaults.shorter_path_budgets);
    cfg_.urgent_delay = within(cfg_.urgent_delay, 0.0, 1e6, defaults.urgent_delay);
    cfg_.urgent_fraction = within(cfg_.urgent_fraction, 0.0, 1.0, defaults.urgent_fraction);
    cfg_.stuck_cuts = within(cfg_.stuck_cuts, uint32_t{1}, uint32_t{1000});
    cfg_.steady_for_ns = within(cfg_.steady_for_ns, 1'000'000, kMaxIntervalNs);
    cfg_.keep_up_fraction = within(cfg_.keep_up_fraction, 0.0, 1.0, defaults.keep_up_fraction);
    cfg_.delivered_floor_fraction =
        within(cfg_.delivered_floor_fraction, 0.0, 1.0, defaults.delivered_floor_fraction);
    cfg_.startup_doubling_ns = within(cfg_.startup_doubling_ns, 1'000'000, kMaxIntervalNs);
    cfg_.hold_ns = std::min(cfg_.hold_ns, kMaxIntervalNs);
    cfg_.freeze_after_ns = std::min(cfg_.freeze_after_ns, kMaxIntervalNs);
    cfg_.backoff_after_ns = within(cfg_.backoff_after_ns, cfg_.freeze_after_ns, kMaxIntervalNs);
    cfg_.backoff_every_ns = within(cfg_.backoff_every_ns, 1'000'000, kMaxIntervalNs);
    cfg_.max_step_ns = within(cfg_.max_step_ns, 1'000'000, kMaxIntervalNs);

    threshold_ns_ = static_cast<uint64_t>(static_cast<double>(cfg_.budget_ns) * cfg_.threshold_fraction);
    rate_ = static_cast<double>(cfg_.start_rate);
}

uint64_t RateController::rate() const {
    return std::max<uint64_t>(1, static_cast<uint64_t>(rate_ + 0.5));
}

void RateController::clamp_rate() {
    const double top = static_cast<double>(cfg_.max_rate != 0 ? cfg_.max_rate : kMaxRate);
    rate_ = std::min(std::max(rate_, static_cast<double>(cfg_.min_rate)), top);
}

void RateController::remember(uint64_t now_ns, bool force) {
    if (history_len_ > 0 && !force) {
        const Past& newest = history_[(history_next_ + kHistory - 1) % kHistory];
        if (now_ns - newest.at_ns < kHistoryStepNs) {
            return;
        }
    }
    history_[history_next_] = Past{now_ns, rate_};
    history_next_ = (history_next_ + 1) % kHistory;
    history_len_ = std::min(history_len_ + 1, kHistory);
}

// The lowest rate allowed at any moment from `from_ns` until now: the rate in
// force at `from_ns`, every rate recorded since, and the current one.
double RateController::lowest_allowed_since(uint64_t from_ns) const {
    double lowest = rate_;
    // Walk from the newest record back; the first one at or before `from_ns`
    // is the rate that was in force when the window opened.
    for (size_t i = 0; i < history_len_; ++i) {
        const Past& past = history_[(history_next_ + kHistory - 1 - i) % kHistory];
        lowest = std::min(lowest, past.rate);
        if (past.at_ns <= from_ns) {
            break;
        }
    }
    return lowest;
}

// The average rate allowed from `from_ns` until `now_ns`. Each record's rate
// was in force from its moment until the next record's.
double RateController::mean_allowed_since(uint64_t from_ns, uint64_t now_ns) const {
    double sum = 0;
    uint64_t until = now_ns;
    for (size_t i = 0; i < history_len_ && until > from_ns; ++i) {
        const Past& past = history_[(history_next_ + kHistory - 1 - i) % kHistory];
        const uint64_t start = std::min(std::max(past.at_ns, from_ns), until);
        sum += past.rate * static_cast<double>(until - start);
        until = start;
    }
    return until < now_ns ? sum / static_cast<double>(now_ns - until) : rate_;
}

// How long after a cut before the next one. The cut has to reach the queue
// and the emptier queue has to show up in a measurement, and both take longer
// on a longer path.
uint64_t RateController::hold_period() const {
    if (base_rtt_ns_ == 0) {
        return cfg_.hold_ns;
    }
    const double by_path = static_cast<double>(cfg_.hold_base_ns) +
                           cfg_.hold_round_trips * static_cast<double>(base_rtt_ns_);
    const double longest = static_cast<double>(cfg_.max_hold_ns);
    return std::max(cfg_.hold_ns, static_cast<uint64_t>(std::min(by_path, longest)));
}

void RateController::note_delay(uint64_t now_ns, uint64_t added_ns) {
    const uint64_t slot_ns = std::max<uint64_t>(1, cfg_.steady_for_ns / kDelaySlots);
    const uint64_t slot = now_ns / slot_ns;
    DelaySlot& d = delay_[slot % kDelaySlots];
    if (d.held != slot + 1) {
        d = DelaySlot{slot + 1, added_ns, added_ns};
    } else {
        d.lo = std::min(d.lo, added_ns);
        d.hi = std::max(d.hi, added_ns);
    }
}

// True if the added delay has stayed within `steady_band_ns` for the last
// `steady_for_ns`, with readings for at least two thirds of that time.
bool RateController::delay_sits_still(uint64_t now_ns) const {
    const uint64_t slot_ns = std::max<uint64_t>(1, cfg_.steady_for_ns / kDelaySlots);
    const uint64_t slot = now_ns / slot_ns;
    size_t filled = 0;
    uint64_t lo = UINT64_MAX, hi = 0;
    for (const DelaySlot& d : delay_) {
        if (d.held == 0 || d.held - 1 > slot || slot - (d.held - 1) >= kDelaySlots) {
            continue;  // empty, from the future, or too old
        }
        ++filled;
        lo = std::min(lo, d.lo);
        hi = std::max(hi, d.hi);
    }
    return filled * 3 >= kDelaySlots * 2 && hi - lo < cfg_.steady_band_ns;
}

// Cuts the rate, starting from what got through. While a queue is building,
// what got through is the link's real capacity, however far above it the
// allowed rate had climbed. `shrunk`: the cut is for a link that got slower,
// so what got through is the new limit whatever was learned before.
void RateController::cut(uint64_t now_ns, const ControlInput& in, bool for_delay, bool shrunk) {
    double base = rate_;
    if (in.has_rates) {
        const double delivered = static_cast<double>(in.delivered_rate);
        base = std::min(std::max(delivered, rate_ * cfg_.delivered_floor_fraction), rate_);
    }
    const bool in_startup = state_ == ControlState::kStartup;
    if (calm_since_cut_ && !in_startup && proved_ > 0 &&
        base >= cfg_.proved_trust_fraction * proved_) {
        // One reading of what got through is good to a few percent at best
        // (a packet more or less in the window). A rate that was sent for a
        // whole wait without the delay rising is known to fit.
        base = std::max(base, std::min(proved_, rate_));
    }
    proved_ = 0;

    double depth = 1.0 - cfg_.decrease;
    if (for_delay && calm_since_cut_ && !in_startup) {
        // A queue that has just appeared: take what empties it within one
        // wait between cuts.
        const double queue_ns =
            static_cast<double>(in.added_ns) +
            cfg_.drain_packets * static_cast<double>(std::min(in.packet_ns, kMaxIntervalNs));
        const double drains =
            cfg_.drain_gain * queue_ns / static_cast<double>(std::max<uint64_t>(hold_period(), 1));
        depth = std::min(depth, std::max(cfg_.least_cut, drains));
    }

    // Was pushing past the limit working? Then the next test does not start
    // from the first step again.
    uint32_t resume_step = 0;
    if (calm_since_cut_ && has_limit_ && limit_ > 0 && in.has_rates && cfg_.resume_fraction > 0 &&
        cfg_.test_first > 0) {
        const double pushed = std::min(rate_ / limit_ - 1.0, cfg_.test_stop);
        const double got = static_cast<double>(in.delivered_rate) / limit_ - 1.0;
        if (pushed >= cfg_.resume_from * 0.999 && got >= cfg_.resume_fraction * pushed) {
            const double steps =
                std::floor(std::log2(pushed * cfg_.resume_keep / cfg_.test_first) + 1e-9);
            resume_step = static_cast<uint32_t>(std::min(std::max(steps, 0.0), 30.0));
        }
    }

    // A slight overload during startup is most likely someone else's probing:
    // take the cut, keep doubling.
    // What is acknowledged now was sent one round trip ago, so "allowed" is
    // read that much earlier: while the rate doubles, the two are otherwise
    // several percent apart for no other reason.
    const uint64_t trip = std::min(base_rtt_ns_ + (in.has_delay ? in.added_ns : 0), now_ns);
    const uint64_t then = now_ns - trip;
    const bool stay =
        !shrunk && in_startup && in.has_rates &&
        static_cast<double>(in.delivered_rate) >=
            cfg_.startup_stay_fraction *
                mean_allowed_since(then - std::min(then, in.rate_window_ns), then);
    if (!stay) {
        if (calm_since_cut_ || !has_limit_ || shrunk) {
            limit_ = base;  // new trouble: this is where it appeared
            has_limit_ = true;
            limit_base_ns_ = base_rtt_ns_;
        }
        state_ = ControlState::kSteady;
    }
    calm_since_cut_ = false;
    rate_ = base * (1.0 - depth);
    has_cut_ = true;
    last_cut_ns_ = now_ns;
    curve_from_ns_ = now_ns;
    draining_ = true;
    test_step_ = resume_step;
    has_test_next_ = false;
    // One test in a few starts late. The choice comes from the noise in the
    // measurements, so it differs between two transfers on one link.
    uint64_t dice = now_ns ^ (in.added_ns * 0x9E3779B97F4A7C15ull) ^
                    (in.delivered_rate * 0xBF58476D1CE4E5B9ull) ^
                    (in.sent_rate * 0x94D049BB133111EBull);
    dice ^= dice >> 31;
    dice *= 0xD6E8FEB86659FD93ull;
    dice ^= dice >> 32;
    sit_out_ = resume_step == 0 && cfg_.sit_out_one_in > 0 && dice % cfg_.sit_out_one_in == 0;
}

// One tick of the steady state: wait for the queue to drain, return to the
// limit, then test it.
void RateController::climb(uint64_t now_ns, const ControlInput& in, double doubling) {
    if (!has_limit_) {
        state_ = ControlState::kStartup;
        return;
    }
    const bool calm = in.has_delay && static_cast<double>(in.added_ns) <=
                                          cfg_.calm_fraction * static_cast<double>(threshold_ns_);
    if (draining_) {
        if (!calm && now_ns - curve_from_ns_ < cfg_.drain_wait_ns) {
            return;
        }
        draining_ = false;
        curve_from_ns_ = now_ns;
        gap_ = std::max(limit_ - rate_, 0.0);
        has_test_next_ = false;
    }

    const double since_s = static_cast<double>(now_ns - curve_from_ns_) / 1e9;
    const double return_s =
        std::min(std::max(std::cbrt(gap_ / cfg_.climb_rate),
                          static_cast<double>(cfg_.min_return_ns) / 1e9),
                 static_cast<double>(cfg_.max_return_ns) / 1e9);
    if (since_s < return_s) {
        const double left = 1.0 - since_s / return_s;
        const double target = limit_ - gap_ * left * left * left;
        // Never down, and never faster than startup would go.
        rate_ = std::min(std::max(rate_, target), rate_ * doubling);
        return;
    }

    // Back at the limit: test it. A step lasts one wait between cuts, and
    // at least two measuring windows, so that the rates can show it.
    uint64_t step_lasts = hold_period();
    if (in.has_rates) {
        step_lasts = std::min(std::max(step_lasts, 2 * std::min(in.rate_window_ns, kMaxIntervalNs)),
                              std::max(cfg_.max_hold_ns, step_lasts));
    }
    if (!has_test_next_) {
        has_test_next_ = true;
        test_from_ns_ = curve_from_ns_ + static_cast<uint64_t>(return_s * 1e9);
        if (sit_out_) {
            test_from_ns_ += static_cast<uint64_t>(cfg_.sit_out_steps * static_cast<double>(step_lasts));
            sit_out_ = false;
        }
        test_next_ns_ = test_from_ns_ + step_lasts;
        held_ = std::max(rate_, limit_ * (1.0 + cfg_.test_first));
    }
    if (now_ns < test_from_ns_) {
        rate_ = std::min(std::max(rate_, limit_), rate_ * doubling);  // resting at the limit
        return;
    }
    // Did the sender use what it was allowed? Counted in whole packets, the
    // sent rate is only good to about a packet in the window.
    bool sent_it = true;
    if (in.has_rates) {
        double slack = 1.0 - cfg_.test_sent_fraction;
        if (in.packet_ns > 0 && in.rate_window_ns > 0) {
            slack = std::max(slack, std::min(1.5 * static_cast<double>(in.packet_ns) /
                                                 static_cast<double>(in.rate_window_ns),
                                             0.05));
        }
        sent_it = static_cast<double>(in.sent_rate) >= (1.0 - slack) * rate_;
    }
    bool stepped = false;
    if (calm && sent_it && now_ns >= test_next_ns_) {
        proved_ = held_;  // sent for a whole step, and the delay stayed calm
        ++test_step_;
        test_next_ns_ = now_ns + step_lasts;
        stepped = true;
    }
    const double excess = cfg_.test_first * std::exp2(static_cast<double>(test_step_));
    if (excess >= cfg_.test_stop) {
        state_ = ControlState::kStartup;  // the limit is out of date
        return;
    }
    rate_ = std::min(std::max(rate_, limit_ * (1.0 + excess)), rate_ * doubling);
    if (stepped) {
        held_ = rate_;  // the next step starts from here
    }
}

// The delay that would not go away is the path, not a queue: forget what was
// learned on the old path and find the rate again.
void RateController::path_changed(uint64_t now_ns) {
    state_ = ControlState::kStartup;
    has_limit_ = false;
    proved_ = 0;
    calm_since_cut_ = true;
    unhelpful_ = 0;
    has_cut_delay_ = false;
    // The caller's fresh baseline needs a moment to show in the readings.
    has_cut_ = true;
    last_cut_ns_ = now_ns;
    for (DelaySlot& d : delay_) {
        d = DelaySlot{};
    }
}

ControlOutput RateController::tick(uint64_t now_ns, const ControlInput& in) {
    if (!started_) {
        started_ = true;
        last_tick_ns_ = now_ns;
        first_tick_ns_ = now_ns;
        last_signal_ns_ = now_ns;  // "no measurement" is timed from the first tick
    }
    now_ns = std::max(now_ns, last_tick_ns_);  // time never runs backwards in here
    const uint64_t step_ns = std::min(now_ns - last_tick_ns_, cfg_.max_step_ns);
    last_tick_ns_ = now_ns;
    if (in.base_rtt_ns != 0) {
        base_rtt_ns_ = in.base_rtt_ns;
    }

    ControlOutput out;

    const bool over = in.has_delay && in.added_ns > threshold_ns_;
    if (in.has_delay) {
        had_signal_ = true;
        last_signal_ns_ = now_ns;
        last_reading_over_ = over;
        has_backoff_ = false;
        note_delay(now_ns, in.added_ns);
        if (!over) {
            calm_since_cut_ = true;
        }
    }
    const uint64_t silent_ns = now_ns - last_signal_ns_;
    const double doubling =
        std::exp2(static_cast<double>(step_ns) / static_cast<double>(cfg_.startup_doubling_ns));

    // The limit was learned while someone else's queue made the path look
    // longer, and that queue has gone: find the rate again.
    if (state_ == ControlState::kSteady && has_limit_ && cfg_.shorter_path_budgets > 0 &&
        base_rtt_ns_ != 0 &&
        static_cast<double>(base_rtt_ns_) +
                cfg_.shorter_path_budgets * static_cast<double>(cfg_.budget_ns) <
            static_cast<double>(limit_base_ns_)) {
        state_ = ControlState::kStartup;
        has_limit_ = false;
        proved_ = 0;
        unhelpful_ = 0;
        has_cut_delay_ = false;
    }

    if (state_ == ControlState::kHolding && in.has_delay) {
        if (!over) {
            // Whoever filled the queue has stopped: find the rate again.
            state_ = ControlState::kStartup;
            has_limit_ = false;
            proved_ = 0;
            unhelpful_ = 0;
            has_cut_delay_ = false;
        } else if (delay_sits_still(now_ns)) {
            path_changed(now_ns);
            out.event = ControlEvent::kRebase;
        }
        // Otherwise hold: neither cut nor climb.
    } else if (over && !in.loss && !in.has_rates && !has_cut_ &&
               state_ == ControlState::kStartup && now_ns - first_tick_ns_ < cfg_.early_ns &&
               static_cast<double>(in.added_ns) <=
                   cfg_.early_limit * static_cast<double>(threshold_ns_)) {
        // Too early to judge whose queue this is: neither cut nor climb.
    } else if (over || in.loss) {
        if (!has_cut_ || now_ns - last_cut_ns_ >= hold_period()) {
            urgent_done_ = false;
            bool cutting = true;
            if (over) {
                const bool helped =
                    has_cut_delay_ && static_cast<double>(in.added_ns) <
                                          cfg_.helping_fraction * static_cast<double>(cut_delay_ns_);
                unhelpful_ = (helped || calm_since_cut_) ? 1 : unhelpful_ + 1;
                has_cut_delay_ = true;
                cut_delay_ns_ = in.added_ns;
                if (unhelpful_ > cfg_.stuck_cuts) {
                    if (delay_sits_still(now_ns)) {
                        path_changed(now_ns);
                        out.event = ControlEvent::kRebase;
                        cutting = false;
                    } else if (cfg_.hold_when_crowded) {
                        state_ = ControlState::kHolding;
                        cutting = false;
                    }
                }
            }
            if (cutting) {
                cut(now_ns, in, over);
                out.event = over ? ControlEvent::kCutDelay : ControlEvent::kCutLoss;
            }
        } else if (over && !in.loss && !urgent_done_ && unhelpful_ <= 1 && in.has_rates &&
                   in.rate_window_ns > 0 &&
                   cfg_.urgent_delay > 0 && now_ns - last_cut_ns_ >= in.rate_window_ns &&
                   static_cast<double>(in.added_ns) >
                       cfg_.urgent_delay * static_cast<double>(threshold_ns_) &&
                   static_cast<double>(in.delivered_rate) < cfg_.urgent_fraction * rate_) {
            // The last cut was plainly not enough: the delay is far over and,
            // measured entirely since that cut, much less gets through than
            // is allowed. The link got slower; waiting would fill the queue.
            // (Only after a cut for a fresh queue: once a cut has failed to
            // lower the delay, the queue may well be someone else's, and
            // that case has its own rules.)
            urgent_done_ = true;
            has_cut_delay_ = true;
            cut_delay_ns_ = in.added_ns;
            cut(now_ns, in, true, true);
            out.event = ControlEvent::kCutDelay;
        }
        // Otherwise the last cut is still taking effect: wait.
    } else if (!in.has_delay && silent_ns >= cfg_.backoff_after_ns) {
        // Flying blind for too long: come down a step at a time.
        if (!has_backoff_ || now_ns - last_backoff_ns_ >= cfg_.backoff_every_ns) {
            if (!has_backoff_ && (calm_since_cut_ || !has_limit_)) {
                limit_ = rate_;  // the rate to come back to when sight returns
                has_limit_ = true;
                limit_base_ns_ = base_rtt_ns_;
            }
            calm_since_cut_ = false;
            rate_ *= cfg_.decrease;
            proved_ = 0;
            state_ = ControlState::kSteady;
            has_backoff_ = true;
            last_backoff_ns_ = now_ns;
            curve_from_ns_ = now_ns;
            draining_ = true;
            test_step_ = 0;
            has_test_next_ = false;
            out.event = ControlEvent::kBackoff;
        }
    } else if (!had_signal_ || silent_ns >= cfg_.freeze_after_ns ||
               (!in.has_delay && last_reading_over_)) {
        // No measurement yet, none recently, or the last one was over the
        // threshold and nothing has been heard since: do not climb.
        out.frozen = true;
    } else if (state_ == ControlState::kHolding) {
        // Holding through a short gap in the measurements.
    } else if (in.has_rates &&
               static_cast<double>(in.sent_rate) <
                   cfg_.keep_up_fraction *
                       lowest_allowed_since(now_ns - std::min(now_ns, in.rate_window_ns))) {
        out.limited = true;
    } else {
        if (state_ == ControlState::kSteady) {
            climb(now_ns, in, doubling);
        }
        if (state_ == ControlState::kStartup) {
            rate_ *= doubling;
        }
    }

    clamp_rate();
    remember(now_ns, out.event != ControlEvent::kNone);

    out.rate = rate();
    out.state = state_;
    return out;
}

}  // namespace netload
