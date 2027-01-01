// RC-02 non-redeemable interoperability interface, not a production seal API.
#pragma once
#include <stdint.h>
#ifdef __cplusplus
extern "C" {
#endif
int rp_evaluate(uint64_t height, const uint8_t* work, uint64_t nonce, uint8_t* mix, uint8_t* result);
int rp_params(uint64_t height, uint32_t* pages, uint32_t* cache_items, uint8_t* seed);
int rp_preimage(uint64_t height, const uint8_t* work, uint8_t* header);
int rp_dataset(uint64_t height, uint32_t start, uint32_t count, uint8_t* out, uint64_t size);
#ifdef __cplusplus
}
#endif
