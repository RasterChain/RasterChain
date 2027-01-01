// RasterPoW-Lab/1 OpenCL 1.2 data path. Caller supplies explicit jobs and nonces.
// No target, search, mutable address, submission or network access.
// Keccak-f[800] is prepended from the pinned Apache-2.0 reference.
// ProgPoW 0.9.3 integer lane semantics. One 16-lane tile per input.
#define BASIS 0x811c9dc5u
inline uint combine(uint a,uint b){return (a^b)*16777619u;}
inline uint swap32(uint x){return as_uint(as_uchar4(x).wzyx);}
inline uint draw(uint4 *r){
    r->x=36969u*(r->x&65535u)+(r->x>>16);
    r->y=18000u*(r->y&65535u)+(r->y>>16);
    r->z^=r->z<<17;r->z^=r->z>>13;r->z^=r->z<<5;
    r->w=69069u*r->w+1234567u;
    return (((r->x<<16)+r->y)^r->w)+r->z;
}

// A device need not support a single allocation as large as the dataset.
// Each page has 16 uint4 lane values. No address is truncated at 2 GiB.
__kernel __attribute__((reqd_work_group_size(64,1,1)))
void evaluate(__global const uint* headers,__global const ulong* nonces,
              uint page_count,__global uint* output,
              /*PAGE_PARAMETERS*/) {
    const uint lid=get_local_id(0);
    const uint lane=lid&15u;
    const uint tile=lid>>4;
    const size_t row=get_global_id(0)>>4;
    __local uint2 seeds[4];
    __local uint page[4], reduced[64], cache[4096];
    for(uint v=lid;v<1024;v+=64) vstore4(seg0[v],v,cache);
    if(lane==0){
        uint a[25]={0};
        for(uint i=0;i<8;++i)a[i]=headers[row*8+i];
        a[8]=(uint)nonces[row];a[9]=(uint)(nonces[row]>>32);
        ethash_keccakf800(a);
        seeds[tile]=(uint2)(swap32(a[1]),swap32(a[0]));
    }
    barrier(CLK_LOCAL_MEM_FENCE);
    const uint2 seed=seeds[tile];
    const uint z=combine(BASIS,seed.x), w=combine(z,seed.y);
    const uint j=combine(w,lane);
    uint4 rng=(uint4)(z,w,j,combine(j,lane));
    uint regs[32];
    #pragma unroll
    for(uint i=0;i<32;++i)regs[i]=draw(&rng);
    for(uint step=0;step<64;++step){
        if(lane==(step&15u))page[tile]=regs[0]%page_count;
        barrier(CLK_LOCAL_MEM_FENCE);
        const uint index=page[tile];
        const uint offset=((index&0xfffffu)<<4)+((lane^step)&15u);
        barrier(CLK_LOCAL_MEM_FENCE);
        uint4 words=(uint4)(0);
        switch(index>>20){
            /*PAGE_SELECT*/
        }
        // The register permutation and operators are compile-time constants
        // for each 60-height program, with all 64 rounds using the same code.
        /*PROGRAM*/
    }
    uint laneHash=BASIS;
    #pragma unroll
    for(uint i=0;i<32;++i)laneHash=combine(laneHash,regs[i]);
    reduced[lid]=laneHash;
    barrier(CLK_LOCAL_MEM_FENCE);
    if(lane==0){
        uint a[25]={0};
        for(uint i=0;i<8;++i){
            a[i]=headers[row*8+i];
            a[10+i]=combine(combine(BASIS,reduced[lid+i]),reduced[lid+i+8]);
            output[16*row+i]=a[10+i];
        }
        a[8]=seed.x; a[9]=seed.y;
        ethash_keccakf800(a);
        for(uint i=0;i<8;++i)output[16*row+8+i]=a[i];
    }
}
