// Tests of the C ABI as Go sees it.
#include "netload_core.h"

#include "check.hpp"

static void test_abi_version() {
    CHECK_EQ(nl_core_abi_version(), NL_CORE_ABI_VERSION);
    CHECK(nl_core_abi_version() >= 1);
}

static void test_bucket_through_c_abi() {
    // 1,000,000 bytes/s, 5 ms deep, 1,000-byte quantum.
    nl_bucket* b = nl_bucket_new(1'000'000, 5'000'000, 0);
    CHECK(b != nullptr);
    if (b == nullptr) {
        return;
    }
    uint64_t wait = 123;
    CHECK_EQ(nl_bucket_take(b, 0, 4000, 1000, &wait), 0);
    CHECK_EQ(wait, 1'000'000);  // 1,000 bytes at 1 MB/s is 1 ms

    CHECK_EQ(nl_bucket_take(b, 3'000'000, 4000, 1000, &wait), 3000);
    CHECK_EQ(wait, 0);

    nl_bucket_set_rate(b, 2'000'000, 3'000'000);
    CHECK_EQ(nl_bucket_take(b, 3'000'000, 4000, 1000, &wait), 0);
    CHECK_EQ(wait, 500'000);  // twice the rate, half the wait

    nl_bucket_free(b);
    nl_bucket_free(nullptr);  // must be harmless
}

int main() {
    test_abi_version();
    test_bucket_through_c_abi();
    return finish("core_test");
}
