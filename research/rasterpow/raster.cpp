// RasterPoW-Lab/1. Isolated interoperability experiment.
// Uses the original Apache-2.0 light cache, page construction and ProgPoW
// transform. Neither the upstream DAG nor its header is a valid lab context.
#include "raster.h"
#include <ethash/progpow.hpp>
#include <ethash/keccak.hpp>
#include "lib/ethash/ethash-internal.hpp"
#include "lib/ethash/primes.h"
#include <algorithm>
#include <array>
#include <climits>
#include <cstring>
#include <memory>
#include <mutex>
#include <vector>

namespace {
constexpr uint64_t epoch_heights = 120960, program_heights = 60;
constexpr char cache_domain[] = "RasterChain/RasterPoW/lab1/cache";
constexpr char work_domain[] = "RasterChain/RasterPoW/lab1/work";
static_assert(progpow::period_length == 10 && sizeof(ethash::hash2048) == 256, "unexpected library");
static_assert(sizeof(int)==4 && CHAR_BIT==8, "unsupported ABI");

bool in_range(uint64_t height) {
    return height != 0 && height/program_heights <= uint64_t(INT_MAX)/progpow::period_length;
}
void be64(uint8_t* out, uint64_t value) {
    for (unsigned i=0;i<8;++i) out[7-i]=uint8_t(value>>(8*i));
}
struct sizes {
    int epoch, cache, pages;
    ethash::hash256 seed;
    explicit sizes(uint64_t h):epoch(int(h/epoch_heights)) {
        const int step=std::min(epoch,128);
        // Units of 64 bytes for light cache, 256 bytes for full lookups.
        cache=ethash_find_largest_prime(524288+step*2048);
        pages=ethash_find_largest_prime(8388608+step*32768);
        uint8_t input[sizeof(cache_domain)+8];
        std::memcpy(input,cache_domain,sizeof(cache_domain)); // includes null
        be64(input+sizeof(cache_domain),uint64_t(epoch));
        seed=ethash::keccak256(input,sizeof(input));
    }
};

struct epoch_cache {
    const sizes limits;
    std::vector<ethash::hash512> light;
    std::array<uint32_t,4096> l1{};
    const ethash::epoch_context context;
    explicit epoch_cache(uint64_t height):
        limits(height),light(size_t(limits.cache)),
        context{limits.epoch,limits.cache,light.data(),l1.data(),2*limits.pages} {
        ethash::build_light_cache(light.data(),limits.cache,limits.seed);
        for (uint32_t i=0;i<64;++i) {
            const auto page=ethash::calculate_dataset_item_2048(context,i);
            std::memcpy(l1.data()+64*i,page.bytes,sizeof(page));
        }
    }
};
// Immutable cache objects, not accepted network data. A replacement cannot
// invalidate a concurrent verification. Keep the two most recent contexts.
std::shared_ptr<const epoch_cache> acquire(uint64_t height) {
    static std::mutex guard;
    static std::shared_ptr<const epoch_cache> first,second;
    std::lock_guard<std::mutex> lock(guard);
    const int epoch=int(height/epoch_heights);
    if (first && first->limits.epoch==epoch) return first;
    if (second && second->limits.epoch==epoch) {
        std::swap(first,second);
        return first;
    }
    auto fresh=std::make_shared<epoch_cache>(height);
    second=first;
    first=fresh;
    return first;
}
} // namespace

extern "C" int rp_params(uint64_t height,uint32_t* pages,uint32_t* cache_items,uint8_t* seed) {
    if (!in_range(height)||!pages||!cache_items||!seed) return -1;
    const sizes s(height);
    *pages=uint32_t(s.pages);
    *cache_items=uint32_t(s.cache);
    std::memcpy(seed,s.seed.bytes,32);
    return 0;
}

extern "C" int rp_preimage(uint64_t height,const uint8_t* work,uint8_t* out) {
    if (!in_range(height)||!work||!out||
        std::all_of(work,work+32,[](uint8_t b){return b==0;})) return -1;
    uint8_t bytes[sizeof(work_domain)+8+32];
    std::memcpy(bytes,work_domain,sizeof(work_domain));
    be64(bytes+sizeof(work_domain),height);
    std::memcpy(bytes+sizeof(work_domain)+8,work,32);
    const auto header=ethash::keccak256(bytes,sizeof(bytes));
    std::memcpy(out,header.bytes,32);
    return 0;
}

extern "C" int rp_evaluate(uint64_t height,const uint8_t* work,uint64_t nonce,uint8_t* mix,uint8_t* result) {
    ethash::hash256 header{};
    if (!mix||!result||rp_preimage(height,work,header.bytes)!=0) return -1;
    try {
        const auto cache=acquire(height);
        const int selector=int((height/program_heights)*progpow::period_length);
        const auto output=progpow::hash(cache->context,selector,header,nonce);
        std::memcpy(mix,output.mix_hash.bytes,32);
        std::memcpy(result,output.final_hash.bytes,32);
        return 0;
    } catch (...) {return -2;}
}

extern "C" int rp_dataset(uint64_t height,uint32_t start,uint32_t count,uint8_t* out,uint64_t size) {
    if (!in_range(height)||!out||!count||size!=uint64_t(count)*256) return -1;
    if (uint64_t(start)+count>uint32_t(sizes(height).pages)) return -1;
    try {
        const auto cache=acquire(height);
        for(uint32_t i=0;i<count;++i){
            const auto page=ethash::calculate_dataset_item_2048(cache->context,start+i);
            std::memcpy(out+size_t(i)*256,page.bytes,256);
        }
        return 0;
    } catch (...) {return -2;}
}
