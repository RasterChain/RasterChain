// Private Linux OpenCL worker. The cached ICD loader has no SDK headers.
#include "worker.h"
#include "raster.h"
#include <cstring>
#include <memory>
#include <new>

namespace {
using u32 = uint32_t;
using u64 = uint64_t;
using handle = void*;
using event = handle;
constexpr u64 cpu = 2, gpu = 4, readOnly = 4, writeOnly = 2, copyHost = 32;
constexpr u32 chunk = 256u << 20;
// OpenCL 1.2 host ABI subset for the pinned 64-bit Linux runtime.
static_assert(sizeof(size_t)==8 && sizeof(int)==4, "unsupported worker ABI");
extern "C" {
int clGetPlatformIDs(u32,handle*,u32*);
int clGetPlatformInfo(handle,u32,size_t,void*,size_t*);
int clGetDeviceIDs(handle,u64,u32,handle*,u32*);
int clGetDeviceInfo(handle,u32,size_t,void*,size_t*);
handle clCreateContext(const intptr_t*,u32,const handle*,
                       void(*)(const char*,const void*,size_t,void*),void*,int*);
handle clCreateCommandQueue(handle,handle,u64,int*);
handle clCreateProgramWithSource(handle,u32,const char**,const size_t*,int*);
int clBuildProgram(handle,u32,const handle*,const char*,void(*)(handle,void*),void*);
handle clCreateKernel(handle,const char*,int*);
handle clCreateBuffer(handle,u64,size_t,void*,int*);
int clSetKernelArg(handle,u32,size_t,const void*);
int clEnqueueWriteBuffer(handle,handle,u32,size_t,size_t,const void*,u32,const event*,event*);
int clEnqueueReadBuffer(handle,handle,u32,size_t,size_t,void*,u32,const event*,event*);
int clEnqueueNDRangeKernel(handle,handle,u32,const size_t*,const size_t*,const size_t*,u32,const event*,event*);
int clReleaseMemObject(handle);
int clReleaseKernel(handle);
int clReleaseProgram(handle);
int clReleaseCommandQueue(handle);
int clReleaseContext(handle);
}
template<typename T> bool info(handle device,u32 key,T& out) {
    return clGetDeviceInfo(device,key,sizeof(out),&out,nullptr)==0;
}
}

struct rp_worker {
    handle device{}, context{}, queue{}, kernel{}, headers{}, nonces{}, output{}, segments[12]{};
    u32 pages{}, required{}, loaded{}, period{};
    u64 epoch{};
    ~rp_worker() {
        if (kernel) clReleaseKernel(kernel);
        for (auto mem:segments) if (mem) clReleaseMemObject(mem);
        if (headers) clReleaseMemObject(headers);
        if (nonces) clReleaseMemObject(nonces);
        if (output) clReleaseMemObject(output);
        if (queue) clReleaseCommandQueue(queue);
        if (context) clReleaseContext(context);
    }
};

extern "C" void rp_close(rp_worker* w) { delete w; }

// Return a root device only on an unambiguous UUID match across all ICDs.
extern "C" void* rp_find_gpu(const uint8_t* uuid) {
    handle platforms[16]{}, devices[64]{}, match{};
    u32 n{};
    if (!uuid || clGetPlatformIDs(16,platforms,&n) || n>16) return nullptr;
    for (u32 i=0;i<n;++i) {
        u32 count{};
        int status=clGetDeviceIDs(platforms[i],gpu,64,devices,&count);
        if (status==-1) continue; // CL_DEVICE_NOT_FOUND
        if (status || count>64) return nullptr;
        for (u32 j=0;j<count;++j) {
            u32 vendor{};
            if (!info(devices[j],0x1001,vendor) || vendor!=0x10de) continue;
            uint8_t id[16]{};
            size_t size{};
            // CL_DEVICE_UUID_KHR
            if (clGetDeviceInfo(devices[j],0x106a,sizeof(id),id,&size) || size!=sizeof(id)) continue;
            if (std::memcmp(id,uuid,sizeof(id))) continue;
            if (match) return nullptr;
            match=devices[j];
        }
    }
    return match;
}

static rp_worker* open_device(u64 height,u64* bytes,handle device,u64 kind) {
    std::unique_ptr<rp_worker> w(new(std::nothrow) rp_worker);
    u32 little{}, cache{};
    u64 type{}, alloc{}, memory{};
    uint8_t seed[32];
    if (!w || !bytes || !device || rp_params(height,&w->pages,&cache,seed)) return nullptr;
    *bytes=u64(w->pages)*256;
    w->epoch=height/120960;
    w->required=(*bytes+chunk-1)/chunk;
    if (w->required<8 || w->required>12 ||
        !info(device,0x1000,type) || type!=kind ||
        !info(device,0x1026,little) || !little ||
        !info(device,0x1010,alloc) || alloc<chunk ||
        !info(device,0x101f,memory) || memory<u64(w->pages)*256+(1u<<25)) return nullptr;
    w->context=clCreateContext(nullptr,1,&device,nullptr,nullptr,nullptr);
    if (!w->context) return nullptr;
    w->device=device;
    w->queue=clCreateCommandQueue(w->context,device,0,nullptr);
    w->headers=clCreateBuffer(w->context,readOnly,128,nullptr,nullptr);
    w->nonces=clCreateBuffer(w->context,readOnly,32,nullptr,nullptr);
    w->output=clCreateBuffer(w->context,writeOnly,256,nullptr,nullptr);
    if (!w->queue || !w->headers || !w->nonces || !w->output) return nullptr;
    return w.release();
}

extern "C" rp_worker* rp_open(u64 height,u64* bytes) {
    // Require the isolated PoCL ICD. Never request GPU devices on this path.
    handle platform{}, device{};
    char name[128]{};
    u32 count{}, units{};
    if (clGetPlatformIDs(1,&platform,&count) || count!=1 ||
        clGetPlatformInfo(platform,0x0902,sizeof(name),name,nullptr) ||
        std::strcmp(name,"Portable Computing Language") ||
        clGetDeviceIDs(platform,cpu,1,&device,nullptr) ||
        !info(device,0x1002,units) || units>2) return nullptr;
    return open_device(height,bytes,device,cpu);
}

extern "C" rp_worker* rp_open_gpu(u64 height,u64* bytes,handle device) {
    return open_device(height,bytes,device,gpu);
}

extern "C" int rp_upload(rp_worker* w,const uint8_t* data,u32 size) {
    if (!w || !data || w->loaded>=w->required ||
        size!=(w->loaded+1==w->required ? u64(w->pages)*256-u64(w->loaded)*chunk : chunk)) return -1;
    auto& segment=w->segments[w->loaded];
    if (segment) return -1;
    segment=clCreateBuffer(w->context,readOnly|copyHost,size,const_cast<uint8_t*>(data),nullptr);
    if (!segment) return -1;
    ++w->loaded;
    return 0;
}

extern "C" const char* rp_template(u32 segments) {
    static const char* const templates[5]={
#include "lanes.inc"
    };
    return segments>=8 && segments<=12 ? templates[segments-8] : nullptr;
}

// Keep the previous kernel available if compilation or argument binding fails.
extern "C" int rp_prepare(rp_worker* w,u32 period,const uint8_t* data,u32 size) {
    if (!w || w->loaded!=w->required || period/(120960/60)!=w->epoch || !data || !size) return -1;
    const char* code=reinterpret_cast<const char*>(data);
    const size_t length=size;
    handle program=clCreateProgramWithSource(w->context,1,&code,&length,nullptr);
    if (!program) return -1;
    handle next=clBuildProgram(program,1,&w->device,"-cl-std=CL1.2",nullptr,nullptr)
        ? nullptr : clCreateKernel(program,"evaluate",nullptr);
    clReleaseProgram(program); // The kernel retains its own reference.
    if (!next) return -1;
    bool ok=!clSetKernelArg(next,0,sizeof(handle),&w->headers) &&
            !clSetKernelArg(next,1,sizeof(handle),&w->nonces) &&
            !clSetKernelArg(next,2,sizeof(u32),&w->pages) &&
            !clSetKernelArg(next,3,sizeof(handle),&w->output);
    for (u32 i=0;ok && i<w->required;++i)
        ok=!clSetKernelArg(next,4+i,sizeof(handle),&w->segments[i]);
    if (!ok) {
        clReleaseKernel(next);
        return -1;
    }
    if (w->kernel) clReleaseKernel(w->kernel);
    w->kernel=next;
    w->period=period;
    return 0;
}

extern "C" int rp_batch(rp_worker* w,u64 height,const uint8_t* job,u64 first,u32 count,uint8_t* output) {
    uint8_t headers[4][32], rows[4][64];
    u64 nonces[4]={first,first,first,first};
    const size_t group=64;
    if (!count || count>4 || first>UINT64_MAX-(count-1) ||
        !w || !w->kernel || !output || !height || height/120960!=w->epoch || height/60!=w->period ||
        rp_preimage(height,job,headers[0])) return -1;
    for (u32 i=1;i<4;++i) {
        std::memcpy(headers[i],headers[0],32);
        if (i<count) nonces[i]=first+i;
    }
    if (clEnqueueWriteBuffer(w->queue,w->headers,1,0,sizeof(headers),headers,0,nullptr,nullptr) ||
        clEnqueueWriteBuffer(w->queue,w->nonces,1,0,sizeof(nonces),nonces,0,nullptr,nullptr) ||
        clEnqueueNDRangeKernel(w->queue,w->kernel,1,nullptr,&group,&group,0,nullptr,nullptr) ||
        clEnqueueReadBuffer(w->queue,w->output,1,0,sizeof(rows),rows,0,nullptr,nullptr)) return -1;
    for (u32 i=count;i<4;++i) if (std::memcmp(rows[i],rows[0],64)) return -1;
    std::memcpy(output,rows,count*sizeof(rows[0]));
    return 0;
}
