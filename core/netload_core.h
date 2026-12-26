/*
 * netload rate core: C ABI.
 *
 * The core is a pure library: no sockets, no threads, no clock. Callers pass
 * in time and measurements and get back a send rate and pacing decisions.
 * This header is the only interface Go (via cgo) uses.
 *
 * Times are nanoseconds on any monotonic clock of the caller's choosing.
 */
#ifndef NETLOAD_CORE_H
#define NETLOAD_CORE_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/* Bump whenever a function signature or struct layout in this header changes. */
#define NL_CORE_ABI_VERSION 6

/* ABI version the compiled library was built with. */
uint32_t nl_core_abi_version(void);

/*
 * Token bucket (see token_bucket.hpp for the full semantics).
 * Not thread-safe: use one bucket from one thread at a time.
 */
typedef struct nl_bucket nl_bucket;

/* Wait time reported when the rate is zero. */
#define NL_WAIT_FOREVER UINT64_MAX

/* Creates an empty bucket. Returns NULL if out of memory. */
nl_bucket* nl_bucket_new(uint64_t rate_bytes_per_s, uint64_t depth_ns, uint64_t now_ns);
void nl_bucket_free(nl_bucket* bucket);

void nl_bucket_set_rate(nl_bucket* bucket, uint64_t rate_bytes_per_s, uint64_t now_ns);
/* Changes how much traffic, as time at the current rate, the bucket may hold. */
void nl_bucket_set_depth(nl_bucket* bucket, uint64_t depth_ns);

/*
 * Asks to send up to `want` bytes now. Returns the bytes granted, in whole
 * multiples of `quantum` unless `want` is smaller than one quantum. If 0 is
 * returned, *wait_ns is how long until the smallest useful grant is available.
 */
uint64_t nl_bucket_take(nl_bucket* bucket, uint64_t now_ns, uint64_t want,
                        uint64_t quantum, uint64_t* wait_ns);

/*
 * Delay estimator (see delay_estimator.hpp for the full semantics): turns
 * round-trip times into the delay being added on top of the path's baseline.
 * Not thread-safe.
 */
typedef struct nl_delay nl_delay;

/* Bits of nl_delay_estimate.flags. */
#define NL_DELAY_HAS_BASELINE 1u
#define NL_DELAY_HAS_CURRENT 2u

typedef struct nl_delay_estimate {
    uint64_t baseline_ns; /* smallest round trip in the long window */
    uint64_t current_ns;  /* smallest round trip in the short window */
    uint64_t added_ns;    /* current - baseline, never negative; needs both flags */
    uint64_t samples;     /* samples accepted so far */
    uint32_t flags;
    uint32_t reserved;
} nl_delay_estimate;

/* A window of 0 selects the default (60 s baseline, 100 ms current).
 * Returns NULL if out of memory. */
nl_delay* nl_delay_new(uint64_t baseline_window_ns, uint64_t current_window_ns);
void nl_delay_free(nl_delay* delay);

/* Records one round-trip time. A value of 0 is ignored. */
void nl_delay_on_sample(nl_delay* delay, uint64_t now_ns, uint64_t rtt_ns);
void nl_delay_get(const nl_delay* delay, uint64_t now_ns, nl_delay_estimate* out);
/* Starts the baseline afresh from the current round trip. Call it when the
 * controller reports NL_CONTROL_EVENT_REBASE. */
void nl_delay_rebase(nl_delay* delay, uint64_t now_ns);

/*
 * Rate controller (see rate_controller.hpp for the full semantics): turns the
 * measured added delay into the rate to send at. Rates are bytes per second.
 * Not thread-safe.
 */
typedef struct nl_control nl_control;

/* Bits of nl_control_config.flags. */
/* When someone else keeps the queue full, keep yielding (cut down to the
 * floor) instead of holding the rate, which is the default. */
#define NL_CONTROL_CFG_YIELD_WHEN_CROWDED 1u

/* Zero in any field selects its default. */
typedef struct nl_control_config {
    uint64_t budget_ns;  /* delay the user tolerates being added (15 ms) */
    uint64_t start_rate; /* rate to start at (125,000: 1 Mbit/s) */
    uint64_t min_rate;   /* floor (12,500: 100 kbit/s) */
    uint64_t max_rate;   /* ceiling; 0 means none */
    uint32_t flags;
    uint32_t reserved;
} nl_control_config;

/* Bits of nl_control_input.flags. */
#define NL_CONTROL_IN_HAS_DELAY 1u /* added_ns is a measurement */
#define NL_CONTROL_IN_HAS_RATES 2u /* sent_rate, delivered_rate and rate_window_ns are set */
#define NL_CONTROL_IN_LOSS 4u      /* packets are being lost */

typedef struct nl_control_input {
    uint64_t added_ns;       /* delay being added now */
    uint64_t sent_rate;      /* bytes/s handed to the network over the window */
    uint64_t delivered_rate; /* bytes/s acknowledged over the window */
    uint64_t rate_window_ns; /* length of that window */
    uint64_t base_rtt_ns;    /* the path's round trip with an empty queue; 0: unknown */
    uint64_t packet_ns;      /* time one full packet takes at the current rate; 0: unknown */
    uint32_t flags;
    uint32_t reserved;
} nl_control_input;

/* Values of nl_control_output.state. */
#define NL_CONTROL_STARTUP 0u /* doubling every second */
#define NL_CONTROL_STEADY 1u  /* returning to the remembered limit, then testing it */
#define NL_CONTROL_HOLDING 2u /* someone else fills the queue: not cutting, not climbing */

/* Values of nl_control_output.event: what this tick did, if anything. */
#define NL_CONTROL_EVENT_NONE 0u
#define NL_CONTROL_EVENT_CUT_DELAY 1u /* cut: added delay over the threshold */
#define NL_CONTROL_EVENT_CUT_LOSS 2u  /* cut: packets were being lost */
#define NL_CONTROL_EVENT_BACKOFF 3u   /* cut: no measurement for too long */
/* The path itself got longer: call nl_delay_rebase on the estimators that
 * feed this controller before its next tick. Not a cut. */
#define NL_CONTROL_EVENT_REBASE 4u

/* Bits of nl_control_output.flags: why the rate did not climb. */
#define NL_CONTROL_OUT_LIMITED 1u /* the sender is not using what it is allowed */
#define NL_CONTROL_OUT_FROZEN 2u  /* no recent delay measurement */

typedef struct nl_control_output {
    uint64_t rate;         /* bytes/s to send at from now on */
    uint64_t threshold_ns; /* added delay above which the rate is cut */
    uint32_t state;
    uint32_t event;
    uint32_t flags;
    uint32_t reserved;
} nl_control_output;

/* A NULL config selects every default. Returns NULL if out of memory. */
nl_control* nl_control_new(const nl_control_config* config);
void nl_control_free(nl_control* control);

/* The rate currently in force, in bytes per second. */
uint64_t nl_control_rate(const nl_control* control);

/* Advances the controller to now_ns with the latest measurements. Call it at
 * a steady interval. */
void nl_control_tick(nl_control* control, uint64_t now_ns, const nl_control_input* in,
                     nl_control_output* out);

#ifdef __cplusplus
}
#endif

#endif /* NETLOAD_CORE_H */
