// Replays recorded controller traces: every input the controller was given
// during a real transfer on the bench, and every decision it made. The
// controller must make the same decisions again.
//
// This guards against changing the controller's behaviour by accident. A
// change made on purpose will fail here, and the answer then is to record the
// traces again (bench/README.md, "Recording a controller trace"), not to
// loosen the check: after the first different decision the recorded link's
// reactions no longer apply, so a trace cannot say whether new behaviour is
// better. The model-link tests in rate_controller_test.cpp judge that.
#include <cinttypes>
#include <cstdio>
#include <cstring>
#include <filesystem>
#include <string>

#include "check.hpp"
#include "netload_core.h"

#ifndef NL_TEST_DATA_DIR
#error "NL_TEST_DATA_DIR must point at core/tests/data"
#endif

namespace {

// Replays one trace. Returns the number of ticks replayed.
long replay(const std::string& path) {
    std::FILE* f = std::fopen(path.c_str(), "r");
    CHECK(f != nullptr);
    if (f == nullptr) {
        return 0;
    }
    char line[512];
    nl_control* control = nullptr;
    long ticks = 0, line_no = 0;
    bool versioned = false;

    while (std::fgets(line, sizeof line, f) != nullptr) {
        ++line_no;
        if (line[0] == '#' || line[0] == '\n') {
            continue;
        }
        if (!versioned) {
            versioned = std::strncmp(line, "netload-control-trace 2", 23) == 0;
            CHECK(versioned);
            if (!versioned) {
                break;
            }
            continue;
        }
        if (std::strncmp(line, "config ", 7) == 0) {
            nl_control_config cfg{};
            unsigned hold = 0;
            const int got = std::sscanf(line + 7, "%" SCNu64 " %" SCNu64 " %" SCNu64 " %" SCNu64 " %u",
                                        &cfg.budget_ns, &cfg.start_rate, &cfg.min_rate,
                                        &cfg.max_rate, &hold);
            CHECK_EQ(got, 5);
            cfg.flags = hold != 0 ? 0u : NL_CONTROL_CFG_YIELD_WHEN_CROWDED;
            CHECK(control == nullptr);
            control = nl_control_new(&cfg);
            continue;
        }
        CHECK(control != nullptr);
        if (control == nullptr) {
            break;
        }
        uint64_t now = 0, rate = 0;
        nl_control_input in{};
        unsigned flags = 0, state = 0, event = 0;
        const int got = std::sscanf(
            line, "%" SCNu64 " %u %" SCNu64 " %" SCNu64 " %" SCNu64 " %" SCNu64 " %" SCNu64
                  " %" SCNu64 " %" SCNu64 " %u %u",
            &now, &flags, &in.added_ns, &in.sent_rate, &in.delivered_rate, &in.rate_window_ns,
            &in.base_rtt_ns, &in.packet_ns, &rate, &state, &event);
        CHECK_EQ(got, 11);
        if (got != 11) {
            break;
        }
        in.flags = flags;
        nl_control_output out{};
        nl_control_tick(control, now, &in, &out);
        ++ticks;
        // One byte per second of slack: the rate is a rounded double, and a
        // different compiler or processor may round the last bit differently.
        const uint64_t off = out.rate > rate ? out.rate - rate : rate - out.rate;
        if (off > 1 || out.state != state || out.event != event) {
            std::fprintf(stderr,
                         "%s:%ld: at %.3f s the controller now decides rate %" PRIu64
                         " state %u event %u; recorded rate %" PRIu64 " state %u event %u\n",
                         path.c_str(), line_no, static_cast<double>(now) / 1e9, out.rate,
                         out.state, out.event, rate, state, event);
            ++g_failures;
            break;  // everything after the first difference follows from it
        }
    }
    std::fclose(f);
    nl_control_free(control);
    return ticks;
}

}  // namespace

int main() {
    int traces = 0;
    for (const auto& entry : std::filesystem::directory_iterator(NL_TEST_DATA_DIR)) {
        if (entry.path().extension() != ".trace") {
            continue;
        }
        ++traces;
        const long ticks = replay(entry.path().string());
        CHECK(ticks > 500);  // a trace worth the name is more than ten seconds
        std::printf("replayed %s: %ld ticks\n", entry.path().filename().string().c_str(), ticks);
    }
    CHECK(traces > 0);
    return finish("replay_test");
}
