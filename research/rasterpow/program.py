"""Build lane instructions from the period, offline. No work IDs or addresses."""
from pathlib import Path
import tarfile
from hashlib import sha256

from build import REFERENCE, SHA256

MASK=(1<<32)-1


def fnv(a,b):
    return ((a^b)*16777619)&MASK


def stream(value):
    low,high=value&MASK,value>>32
    z=fnv(0x811c9dc5,low)
    w=fnv(z,high)
    x=fnv(w,low)
    c=fnv(x,high)
    while True:
        z=36969*(z&65535)+(z>>16)
        w=18000*(w&65535)+(w>>16)
        c=(69069*c+1234567)&MASK
        x^=(x<<17)&MASK
        x^=x>>13
        x^=(x<<5)&MASK
        yield (((((z<<16)+w)&MASK)^c)+x)&MASK


def schedule(period):
    if type(period) is not int or not 0<=period<=214748364:
        raise ValueError("unsupported period")
    rolls=stream(period)
    dst,src=list(range(32)),list(range(32))
    for i in range(31,0,-1):
        for order in (dst,src):
            j=next(rolls)%(i+1)
            order[i],order[j]=order[j],order[i]
    ops=[]
    def merge(d,term,selector):
        rot=((selector>>16)%31)+1
        v=f"regs[{d}]"
        variants=[f"({v}*33u)+({term})",f"({v}^({term}))*33u",
                  f"rotate({v},{rot}u)^({term})",f"rotate({v},{32-rot}u)^({term})"]
        ops.append(v+"="+variants[selector%4]+";")
    slots=iter(dst)
    for i in range(18):
        if i<11:
            merge(next(slots),f"cache[regs[{src[i]}]&4095u]",next(rolls))
        b,a=divmod(next(rolls)%(32*31),32)
        b+=int(b>=a)
        u,v=f"regs[{a}]",f"regs[{b}]"
        terms=[f"{u}+{v}",f"{u}*{v}",f"mul_hi({u},{v})",f"min({u},{v})",
               f"rotate({u},{v})",f"rotate({u},0u-{v})",f"{u}&{v}",f"{u}|{v}",
               f"{u}^{v}",f"clz({u})+clz({v})",f"popcount({u})+popcount({v})"]
        term=terms[next(rolls)%11]
        merge(next(slots),term,next(rolls))
    for i,component in enumerate("xyzw"):
        merge(next(slots) if i else 0,f"words.{component}",next(rolls))
    if next(slots,None) is not None or len(ops)!=33:
        raise ValueError("register permutation incomplete")
    return "\n        ".join(ops)


def source(archive,period,segments):
    if type(segments) is not int or not 1<=segments<=12:
        raise ValueError("segment count")
    if sha256(archive.read_bytes()).hexdigest()!=SHA256:
        raise ValueError("unverified transform")
    with tarfile.open(archive) as tree:
        core=tree.extractfile(f"ethash-{REFERENCE}/lib/keccak/keccakf800.c").read().decode()
    # Retain the published permutation. Adapt only types and address spaces.
    core=core.replace("#include <ethash/keccak.h>","").replace("uint32_t","uint")
    core=core.replace("static const uint round_constants","__constant uint round_constants")
    core=core.replace("void ethash_keccakf800(","static inline void ethash_keccakf800(")
    kernel=Path(__file__).with_name("lanes.cl").read_text()
    kernel=kernel.replace("/*PAGE_PARAMETERS*/",",".join(f"__global const uint4* seg{i}" for i in range(segments)))
    kernel=kernel.replace("/*PAGE_SELECT*/","\n".join(f"case {i}: words=seg{i}[offset];break;" for i in range(segments)))
    return core+"\n"+kernel.replace("/*PROGRAM*/",schedule(period))
