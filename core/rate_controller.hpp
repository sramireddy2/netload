// Rate controller: decides how fast to send so that the delay added for other
// traffic stays near a budget.
//
// The rule is a threshold with a sawtooth:
//
//   * While the added delay is at or under the threshold, the rate climbs.
//     Until the first cut it doubles every second ("startup").
//   * When the added delay goes over the threshold, or packets are being
//     lost, the rate is cut, starting from what actually got through. After
//     a cut the controller waits before cutting again (half a second, longer
//     on a long path), because the queue needs time to drain and the
//     measurement needs time to show it.
//   * How deep the cut is depends on the queue. A queue that has just
//     appeared is cut by what empties it within about one such wait: between
//     5% and 15%, in proportion to the delay measured (plus two packets'
//     worth on a slow link, where one packet is many milliseconds). A second
//     cut for the same queue (no calm reading in between), a cut during
//     startup and a cut for loss are the full 15%.
//   * A cut remembers the rate at which the trouble appeared: the limit. A
//     second cut for the same queue keeps the limit: it says the first cut
//     was not enough, not that the link shrank.
//   * After a cut the rate stays put until the queue has drained (the delay
//     is back under half the threshold; at most 1.5 s). Then it returns to
//     the limit along a curve that flattens as it gets there ("steady"):
//
//         rate = limit - gap * (1 - t / K)^3      gap: limit minus the rate
//         K = cbrt(gap / 0.2 Mbit/s) seconds      after the cut
//
//     K is between 0.5 and 3 seconds. It does not depend on the limit, only
//     on how many bits per second the cut took away: a small transfer that
//     shares a link with a large one is back at its limit sooner.
//   * Back at the limit, the controller tests it: 1% past it, and, each time
//     the delay is still calm after one wait, twice as far past (2%, 4%,
//     8%). Calm at 8%, the limit is plainly out of date (the link got
//     faster, or whoever shared it has gone) and the rate goes back to
//     doubling. A step only counts if the sender really sent that fast: an
//     allowance it did not use tested nothing. And a rate that was sent for
//     a whole wait with the delay calm is known to fit, so the next limit is
//     not set below it on the word of one noisy reading of what got through.
//   * Sharing a link with another transfer. A cut sends the test back to 1%,
//     unless more than half of the push past the limit got through. On a
//     full link a transfer holding share s of it gets (1 - s) of its push
//     through, so "more than half" means "I hold less than half": the limit
//     was this transfer's share, not the link's, and the next test resumes
//     at the step this one reached. The smaller transfer therefore climbs
//     faster than the larger until they are even; alone on a link the rule
//     never fires. Two transfers cut by the same queue would test in step
//     and learn nothing, so about one test in four starts two steps late,
//     the rate resting at the limit meanwhile.
//   * Startup survives a cut it did not cause: if, when the delay went
//     over, at least 90% of what the sender was allowed was getting through,
//     the overload was slight and most likely someone else's probing. The
//     rate is cut but keeps doubling, and no limit is recorded. A transfer
//     that starts on a link another one already fills would otherwise stop
//     at the first sign of that transfer's own sawtooth, with almost nothing.
//     (Allowed, not sent: TCP never sends much faster than the path
//     delivers, so sent and delivered agree even in a gross overshoot. And
//     allowed one round trip earlier: what is acknowledged now was sent
//     then, and while the rate doubles the two differ by several percent.)
//   * For the same reason nothing is decided in a transfer's first second
//     before the first rates are in: delay over the threshold then (up to
//     three times over) neither cuts nor climbs. Without rates there is no
//     telling whose queue it is.
//   * A cut that was plainly not enough does not wait. The link can slow
//     down just after a cut, or the first cut after it slows can start from
//     a reading of what got through that was still catching up. Then the
//     usual wait would let the queue fill for half a second. If, a full
//     measuring window after a cut, the delay is over three thresholds and
//     less than 85% of the rate now allowed is getting through, the rate is
//     cut again at once, from what gets through, and that becomes the limit:
//     the link shrank. One such cut between ordinary ones, and only after a
//     cut for a fresh queue.
//   * A limit goes out of date when the path's own round trip turns out
//     shorter, by more than the budget, than it was when the limit was
//     learned: a competitor's standing queue had been taken for part of the
//     path (see kRebase below) and has gone. The rate doubles again from
//     where it is rather than walking back up to a limit that described the
//     shared link.
//
// The threshold is two thirds of the budget. The queue keeps growing between
// the moment it crosses the threshold and the moment a cut takes effect, so
// the peaks land near the budget rather than the trigger.
//
// When cuts do not help. If several cuts in a row leave the delay where it
// was, the delay is not this sender's doing. Two cases are told apart by how
// the delay behaves:
//
//   * It sits still (within a few milliseconds, for three seconds): the path
//     itself got longer. The controller reports kRebase; the caller measures
//     the baseline afresh and the rate goes back to doubling.
//   * It moves: someone else is filling the queue. By default the controller
//     stops cutting and holds its rate until the delay drops ("holding"): it
//     keeps a share of the link, and is back to speed within seconds of the
//     other traffic stopping. With `hold_when_crowded` off it keeps yielding
//     instead, down to the floor.
//
// Guard rails:
//
//   * The rate stays between a floor and an optional ceiling.
//   * With no delay measurement for a second the rate stops climbing; after
//     three seconds it is cut once a second, down to the floor.
//   * The rate does not climb while the sender is not using what it is
//     already allowed (a slow disk, a stalled process, TCP holding it back):
//     an allowance nobody is using says nothing about what the path can take.
//
// Rates are bytes per second, times are nanoseconds on the caller's monotonic
// clock. Like the rest of the core this has no clock of its own and is not
// thread-safe.
#ifndef NETLOAD_RATE_CONTROLLER_HPP
#define NETLOAD_RATE_CONTROLLER_HPP

#include <cstddef>
#include <cstdint>

namespace netload {

struct ControllerConfig {
    // Delay the user tolerates being added. Zero selects the default.
    uint64_t budget_ns = 0;
    // Rate the transfer starts at. Zero selects the default.
    uint64_t start_rate = 0;
    // The rate never goes below this. Zero selects the default.
    uint64_t min_rate = 0;
    // The rate never goes above this. Zero means no ceiling.
    uint64_t max_rate = 0;

    // What to do when someone else keeps the queue full: true holds the rate
    // once cuts have stopped helping, false yields (keeps cutting).
    bool hold_when_crowded = true;

    // Tuning. The defaults are the values chosen for M4, M5 and the round of
    // fixes after the head-to-head benchmark (PLAN.md).
    double threshold_fraction = 2.0 / 3.0;  // cut threshold, as a share of the budget
    double decrease = 0.85;                 // a full cut multiplies the rate by this
    // A cut for a queue that has just appeared takes `drain_gain` times the
    // queue divided by the wait between cuts, as a share of the rate: enough
    // to empty that queue within the wait, with some to spare. The queue is
    // the measured delay plus `drain_packets` packets' worth, which matters
    // only on slow links. Never less than `least_cut`, never more than a
    // full cut.
    double least_cut = 0.05;
    double drain_gain = 1.5;
    double drain_packets = 2.0;
    uint64_t startup_doubling_ns = 1'000'000'000;
    // Least time between two cuts: `hold_ns`, or `hold_base_ns` plus
    // `hold_round_trips` round trips if that is longer, up to `max_hold_ns`.
    uint64_t hold_ns = 500'000'000;
    uint64_t hold_base_ns = 400'000'000;
    double hold_round_trips = 3.0;
    uint64_t max_hold_ns = 3'000'000'000;
    // The delay is "calm" at or under this share of the threshold.
    double calm_fraction = 0.5;
    // After a cut the rate waits for a calm reading before it climbs, but no
    // longer than this.
    uint64_t drain_wait_ns = 1'500'000'000;
    // The climb back to the limit takes cbrt(gap / climb_rate) seconds, gap
    // being the bytes per second the cut took away, within these bounds.
    double climb_rate = 25'000.0;  // bytes/s per second cubed: 0.2 Mbit/s
    uint64_t min_return_ns = 500'000'000;
    uint64_t max_return_ns = 3'000'000'000;
    // Back at the limit, the rate goes this share past it, and twice as far
    // each time the delay is still calm one wait later. From `test_stop` on
    // it goes back to doubling.
    double test_first = 0.01;
    double test_stop = 0.15;
    // A cut normally sends the test back to its first step. But if the rate
    // was at least `resume_from` past the limit and at least `resume_fraction`
    // of that extra got through, pushing was working: the limit was this
    // transfer's share at the time, not what the link can carry (another
    // transfer made room). The next test then starts at the step this one
    // reached (times `resume_keep`). Half is the natural mark: on a full
    // link a transfer with share s gets (1 - s) of its push through, so this
    // stops at an even split, and alone on a link it never starts. This is
    // what lets a second transfer catch up with the first: steps in percent
    // that always restart at 1% keep whatever ratio the two began with. A
    // `resume_fraction` of zero turns it off.
    double resume_from = 0.04;
    double resume_fraction = 0.5;
    double resume_keep = 1.0;
    // Two transfers that were cut by the same queue return and test in
    // step, and then neither can tell that pushing works. So about one test
    // in `sit_out_one_in` starts `sit_out_steps` steps late, the rate resting
    // at the limit meanwhile: if someone else shares the link, that is their
    // chance to find out. Which tests is decided from the low bits of the
    // measurements at the cut, so two transfers differ and a replay does
    // not. Zero turns it off.
    uint32_t sit_out_one_in = 4;
    double sit_out_steps = 2.0;
    // A step counts only if the sender really sent at least this share of
    // the rate allowed, give or take a packet and a half in the measuring
    // window.
    double test_sent_fraction = 0.985;
    // The rate proved to fit by the last step is the least the next limit
    // can be, unless what got through was under this share of it: then the
    // link really did shrink.
    double proved_trust_fraction = 0.9;
    // A transfer that has only just begun cannot say whose queue it sees: it
    // has no measurement yet of what it sent and what got through. For its
    // first `early_ns` it does not cut for a delay it cannot judge, it just
    // stops climbing, unless the delay is over `early_limit` thresholds.
    // (Without this, a transfer that starts while another one's queue is at
    // its peak is parked at its start rate.)
    uint64_t early_ns = 1'000'000'000;
    double early_limit = 3.0;
    // Startup survives a cut during which at least this share of the rate
    // allowed (averaged over the measuring window) got through. Above 1.5
    // turns this off.
    double startup_stay_fraction = 0.90;

    // A limit is out of date once the path's own round trip is shorter than
    // it was when the limit was learned by more than this many budgets:
    // someone else's queue, counted as part of the path, has gone. 0 turns
    // the rule off.
    double shorter_path_budgets = 1.0;

    // A cut that was plainly not enough is followed by another without
    // waiting out the usual time between cuts: once a full measuring window
    // has passed since the cut, if the delay is over `urgent_delay`
    // thresholds and less than `urgent_fraction` of the rate now allowed is
    // getting through. At most one such cut between ordinary ones, only
    // after a cut for a fresh queue (not once cuts have stopped helping:
    // that queue may be someone else's), and none while packets are being
    // lost (acknowledgements stall then, and what
    // got through reads low for that reason alone). 0 turns the rule off.
    double urgent_delay = 3.0;
    double urgent_fraction = 0.85;
    // A cut "helped" if the delay then fell below this share of what it was.
    // More than `stuck_cuts` cuts in a row that did not help mean the delay
    // is not this sender's doing.
    double helping_fraction = 0.8;
    uint32_t stuck_cuts = 3;
    // The delay "sits still" if it stayed within this band for this long.
    uint64_t steady_band_ns = 4'000'000;
    uint64_t steady_for_ns = 3'000'000'000;
    uint64_t freeze_after_ns = 1'000'000'000;   // no measurement this long: stop climbing
    uint64_t backoff_after_ns = 3'000'000'000;  // no measurement this long: start cutting
    uint64_t backoff_every_ns = 1'000'000'000;
    // The sender counts as keeping up if it sent at least this share of the
    // lowest rate it was allowed during the measuring window.
    double keep_up_fraction = 0.9;
    // A cut starts from the rate that got through, but never from less than
    // this share of the allowed rate: one bad reading cannot collapse the rate.
    double delivered_floor_fraction = 0.5;
    // Longest stretch of time one tick may account for. A stalled caller
    // must not turn into one large jump in rate.
    uint64_t max_step_ns = 100'000'000;
};

struct ControlInput {
    // The delay being added right now, if it could be measured.
    bool has_delay = false;
    uint64_t added_ns = 0;
    // What the connection did over the last `rate_window_ns`: bytes per
    // second handed to the network, and bytes per second acknowledged.
    bool has_rates = false;
    uint64_t sent_rate = 0;
    uint64_t delivered_rate = 0;
    uint64_t rate_window_ns = 0;
    // Packets are being lost.
    bool loss = false;
    // The path's round trip with an empty queue, if known (zero: unknown).
    uint64_t base_rtt_ns = 0;
    // How long one full packet takes at the rate being sent (zero: unknown).
    // A queue is made of whole packets, so the delay is only known to within
    // a packet or two: 14 ms each at 1 Mbit/s, 0.6 ms at 20 Mbit/s.
    uint64_t packet_ns = 0;
};

enum class ControlState : uint32_t {
    kStartup = 0,  // doubling every second
    kSteady = 1,   // returning to the remembered limit, then testing it
    kHolding = 2,  // someone else fills the queue; not cutting, not climbing
};

enum class ControlEvent : uint32_t {
    kNone = 0,
    kCutDelay = 1,  // added delay went over the threshold
    kCutLoss = 2,   // packets were being lost
    kBackoff = 3,   // no measurement for too long
    // The path itself got longer. Not a cut: the caller must measure the
    // baseline afresh (DelayEstimator::rebase) before the next tick.
    kRebase = 4,
};

struct ControlOutput {
    uint64_t rate = 0;  // bytes per second to send at from now on
    ControlState state = ControlState::kStartup;
    ControlEvent event = ControlEvent::kNone;
    // The rate would have climbed, but the sender is not keeping up with it.
    bool limited = false;
    // The rate would have climbed, but there is no recent measurement.
    bool frozen = false;
};

class RateController {
public:
    static constexpr uint64_t kDefaultBudgetNs = 15'000'000;  // 15 ms
    static constexpr uint64_t kDefaultStartRate = 125'000;    // 1 Mbit/s
    static constexpr uint64_t kDefaultMinRate = 12'500;       // 100 kbit/s
    static constexpr uint64_t kMaxRate = 1'000'000'000'000ULL;  // as TokenBucket::kMaxRate

    explicit RateController(const ControllerConfig& config);

    // Advances the controller to `now_ns` with the latest measurements and
    // returns the rate to use. Call it at a steady interval (20 ms is typical).
    ControlOutput tick(uint64_t now_ns, const ControlInput& in);

    uint64_t rate() const;
    uint64_t threshold_ns() const { return threshold_ns_; }
    ControlState state() const { return state_; }
    const ControllerConfig& config() const { return cfg_; }

private:
    // The allowed rate is remembered for a few seconds, coarsely, to answer
    // "what was the least the sender was allowed during this window?".
    static constexpr size_t kHistory = 64;
    static constexpr uint64_t kHistoryStepNs = 50'000'000;
    struct Past {
        uint64_t at_ns;
        double rate;
    };

    // The added delay is remembered coarsely for `steady_for_ns`, to answer
    // "has it sat still?".
    static constexpr size_t kDelaySlots = 30;
    struct DelaySlot {
        uint64_t held;  // slot number plus one; zero means empty
        uint64_t lo;
        uint64_t hi;
    };

    void remember(uint64_t now_ns, bool force);
    double lowest_allowed_since(uint64_t from_ns) const;
    double mean_allowed_since(uint64_t from_ns, uint64_t now_ns) const;
    void clamp_rate();
    uint64_t hold_period() const;
    void note_delay(uint64_t now_ns, uint64_t added_ns);
    bool delay_sits_still(uint64_t now_ns) const;
    void cut(uint64_t now_ns, const ControlInput& in, bool for_delay, bool shrunk = false);
    void climb(uint64_t now_ns, const ControlInput& in, double doubling);
    void path_changed(uint64_t now_ns);

    ControllerConfig cfg_;
    uint64_t threshold_ns_;
    double rate_;
    ControlState state_ = ControlState::kStartup;

    bool started_ = false;
    uint64_t last_tick_ns_ = 0;
    uint64_t first_tick_ns_ = 0;
    // Delay measurements.
    bool had_signal_ = false;
    bool last_reading_over_ = false;
    uint64_t last_signal_ns_ = 0;
    // Cuts.
    bool has_cut_ = false;
    uint64_t last_cut_ns_ = 0;
    bool has_backoff_ = false;
    uint64_t last_backoff_ns_ = 0;
    // The remembered limit. After a cut the rate first waits for the queue to
    // drain (`draining_`, timed from `curve_from_ns_`); then `curve_from_ns_`
    // is the moment the curve back to the limit starts, and `gap_` how far
    // under the limit it starts.
    bool has_limit_ = false;
    double limit_ = 0;
    uint64_t limit_base_ns_ = 0;  // the path's round trip when the limit was learned
    uint64_t curve_from_ns_ = 0;
    bool draining_ = false;
    double gap_ = 0;
    // Testing the limit: how many times the step past it has doubled, and
    // when it may next.
    uint32_t test_step_ = 0;
    bool has_test_next_ = false;
    uint64_t test_next_ns_ = 0;
    // The rate at the start of the step now running.
    double held_ = 0;
    // Whether the next test sits out its first steps (decided at the cut),
    // and until when the test now running does.
    bool sit_out_ = false;
    bool urgent_done_ = false;  // the one urgent cut since the last ordinary cut was taken
    uint64_t test_from_ns_ = 0;
    // The highest rate a completed step proved to fit; zero if none has.
    double proved_ = 0;
    // A reading at or under the threshold has been seen since the last cut.
    bool calm_since_cut_ = true;
    // Cuts in a row that did not lower the delay, and the delay at the last.
    uint32_t unhelpful_ = 0;
    bool has_cut_delay_ = false;
    uint64_t cut_delay_ns_ = 0;
    uint64_t base_rtt_ns_ = 0;

    DelaySlot delay_[kDelaySlots] = {};

    Past history_[kHistory];
    size_t history_len_ = 0;
    size_t history_next_ = 0;
};

}  // namespace netload

#endif  // NETLOAD_RATE_CONTROLLER_HPP
