// Minimal test support: CHECK records a failure and keeps going; finish()
// turns the count into the process exit code.
#ifndef NETLOAD_TESTS_CHECK_HPP
#define NETLOAD_TESTS_CHECK_HPP

#include <cstdio>

inline int g_failures = 0;

#define CHECK(cond)                                                          \
    do {                                                                     \
        if (!(cond)) {                                                       \
            std::fprintf(stderr, "%s:%d: CHECK failed: %s\n", __FILE__,      \
                         __LINE__, #cond);                                   \
            ++g_failures;                                                    \
        }                                                                    \
    } while (0)

// Like CHECK(a == b) but prints both values (as unsigned 64-bit) on failure.
#define CHECK_EQ(a, b)                                                       \
    do {                                                                     \
        const unsigned long long va = static_cast<unsigned long long>(a);    \
        const unsigned long long vb = static_cast<unsigned long long>(b);    \
        if (va != vb) {                                                      \
            std::fprintf(stderr, "%s:%d: CHECK_EQ failed: %s = %llu, %s = %llu\n", \
                         __FILE__, __LINE__, #a, va, #b, vb);                \
            ++g_failures;                                                    \
        }                                                                    \
    } while (0)

inline int finish(const char* name) {
    if (g_failures != 0) {
        std::fprintf(stderr, "%s: %d check(s) failed\n", name, g_failures);
        return 1;
    }
    std::printf("%s: ok\n", name);
    return 0;
}

#endif  // NETLOAD_TESTS_CHECK_HPP
