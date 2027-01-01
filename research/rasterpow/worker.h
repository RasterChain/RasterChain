#pragma once
#include <stdint.h>
#ifdef __cplusplus
extern "C" {
#endif
typedef struct rp_worker rp_worker;
rp_worker* rp_open(uint64_t height, uint64_t* bytes);
void* rp_find_gpu(const uint8_t* uuid);
rp_worker* rp_open_gpu(uint64_t height, uint64_t* bytes, void* device);
const char* rp_template(uint32_t segments);
int rp_prepare(rp_worker*, uint32_t period, const uint8_t* data, uint32_t size);
int rp_upload(rp_worker*, const uint8_t* data, uint32_t size);
int rp_batch(rp_worker*, uint64_t height, const uint8_t* job, uint64_t first, uint32_t count, uint8_t* rows);
void rp_close(rp_worker*);
#ifdef __cplusplus
}
#endif
