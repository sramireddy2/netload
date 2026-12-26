// C ABI wrappers around the C++ core.
#include "netload_core.h"

#include <new>

#include "delay_estimator.hpp"
#include "rate_controller.hpp"
#include "token_bucket.hpp"

struct nl_bucket {
    netload::TokenBucket impl;
};

struct nl_delay {
    netload::DelayEstimator impl;
};

struct nl_control {
    netload::RateController impl;
};

extern "C" {

uint32_t nl_core_abi_version(void) {
    return NL_CORE_ABI_VERSION;
}

nl_bucket* nl_bucket_new(uint64_t rate_bytes_per_s, uint64_t depth_ns, uint64_t now_ns) {
    return new (std::nothrow) nl_bucket{netload::TokenBucket(rate_bytes_per_s, depth_ns, now_ns)};
}

void nl_bucket_free(nl_bucket* bucket) {
    delete bucket;
}

void nl_bucket_set_rate(nl_bucket* bucket, uint64_t rate_bytes_per_s, uint64_t now_ns) {
    bucket->impl.set_rate(rate_bytes_per_s, now_ns);
}

void nl_bucket_set_depth(nl_bucket* bucket, uint64_t depth_ns) {
    bucket->impl.set_depth(depth_ns);
}

uint64_t nl_bucket_take(nl_bucket* bucket, uint64_t now_ns, uint64_t want,
                        uint64_t quantum, uint64_t* wait_ns) {
    return bucket->impl.take(now_ns, want, quantum, wait_ns);
}

nl_delay* nl_delay_new(uint64_t baseline_window_ns, uint64_t current_window_ns) {
    return new (std::nothrow)
        nl_delay{netload::DelayEstimator(baseline_window_ns, current_window_ns)};
}

void nl_delay_free(nl_delay* delay) {
    delete delay;
}

void nl_delay_on_sample(nl_delay* delay, uint64_t now_ns, uint64_t rtt_ns) {
    delay->impl.on_sample(now_ns, rtt_ns);
}

void nl_delay_get(const nl_delay* delay, uint64_t now_ns, nl_delay_estimate* out) {
    const netload::DelayEstimate e = delay->impl.estimate(now_ns);
    out->baseline_ns = e.baseline_ns;
    out->current_ns = e.current_ns;
    out->added_ns = e.added_ns;
    out->samples = e.samples;
    out->flags = (e.has_baseline ? NL_DELAY_HAS_BASELINE : 0u) |
                 (e.has_current ? NL_DELAY_HAS_CURRENT : 0u);
    out->reserved = 0;
}

void nl_delay_rebase(nl_delay* delay, uint64_t now_ns) {
    delay->impl.rebase(now_ns);
}

nl_control* nl_control_new(const nl_control_config* config) {
    netload::ControllerConfig cfg;
    if (config != nullptr) {
        cfg.budget_ns = config->budget_ns;
        cfg.start_rate = config->start_rate;
        cfg.min_rate = config->min_rate;
        cfg.max_rate = config->max_rate;
        cfg.hold_when_crowded = (config->flags & NL_CONTROL_CFG_YIELD_WHEN_CROWDED) == 0;
    }
    return new (std::nothrow) nl_control{netload::RateController(cfg)};
}

void nl_control_free(nl_control* control) {
    delete control;
}

uint64_t nl_control_rate(const nl_control* control) {
    return control->impl.rate();
}

void nl_control_tick(nl_control* control, uint64_t now_ns, const nl_control_input* in,
                     nl_control_output* out) {
    netload::ControlInput input;
    input.has_delay = (in->flags & NL_CONTROL_IN_HAS_DELAY) != 0;
    input.added_ns = in->added_ns;
    input.has_rates = (in->flags & NL_CONTROL_IN_HAS_RATES) != 0;
    input.sent_rate = in->sent_rate;
    input.delivered_rate = in->delivered_rate;
    input.rate_window_ns = in->rate_window_ns;
    input.loss = (in->flags & NL_CONTROL_IN_LOSS) != 0;
    input.base_rtt_ns = in->base_rtt_ns;
    input.packet_ns = in->packet_ns;

    const netload::ControlOutput o = control->impl.tick(now_ns, input);
    out->rate = o.rate;
    out->threshold_ns = control->impl.threshold_ns();
    out->state = static_cast<uint32_t>(o.state);
    out->event = static_cast<uint32_t>(o.event);
    out->flags = (o.limited ? NL_CONTROL_OUT_LIMITED : 0u) | (o.frozen ? NL_CONTROL_OUT_FROZEN : 0u);
    out->reserved = 0;
}

}  // extern "C"
