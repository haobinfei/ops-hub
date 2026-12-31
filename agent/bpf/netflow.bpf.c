// netflow.bpf.c —— 采集「节点上谁连了谁」的四元组。
//
// 挂载点只有一处：raw_tp/inet_sock_set_state（aya 的段名格式是 raw_tp/<name>）。
// 选它而不是 kprobe/tcp_connect：
//   - tcp_connect 入口时源端口（skc_num）还没分配（__inet_hash_connect 在函数内部才做），
//     在入口抓到的 sport 恒为 0，四元组不完整；
//   - inet_sock_set_state 在 tcp_set_state 时触发，此时端点与端口都已就绪，且
//     出向在调用方进程上下文里（SYN_SENT），能拿到真实的 pid/comm/cgroup。
//
// 只发两个状态，避免同一个连接在多条状态迁移上重复上报：
//   TCP_SYN_SENT(2) —— 本机主动发起（出向），current 是发起进程；
//   TCP_SYN_RECV(3) —— 本机接受（入向），current 可能是软中断，pid/comm 不可信。
// 去重与归属交给用户态按四元组聚合，内核里只做最小拷贝。
//
// UDP/DNS 暂不采：udp_sendmsg 是每包触发的热路径，和 tcp_connect 的「每连接一次」
// 不是一个量级，先确认 TCP 链路跑通再决定。

#define SEC(name) __attribute__((section(name), used))

typedef unsigned char __u8;
typedef unsigned short __u16;
typedef unsigned int __u32;
typedef unsigned long long __u64;
typedef long long __s64;

enum {
    TCP_SYN_SENT = 2,
    TCP_SYN_RECV = 3,
};

enum {
    PROBE_SYN_SENT = 1,
    PROBE_SYN_RECV = 2,
};

enum {
    PROTO_TCP = 6,
    PROTO_UDP = 17,
};

// ringbuf 事件：80 字节，字段按 8 字节对齐，用户态按固定偏移解析（见 netflow.rs）。
struct flow_event {
    __u64 ts_ns;       // 0    bpf_ktime_get_ns
    __u8 saddr[16];    // 8    网络字节序；IPv4 只用前 4 字节
    __u8 daddr[16];    // 24
    __u64 cgroup_id;   // 40
    __u32 pid;         // 48   bpf_get_current_pid_tgid 低 32 位（tgid）
    __u32 uid;         // 52   bpf_get_current_uid_gid 低 32 位
    __u16 sport;       // 56   主机字节序
    __u16 dport;       // 58
    __u8 family;       // 60   AF_INET(2) / AF_INET6(10)
    __u8 proto;        // 61   IPPROTO_TCP(6)
    __u8 probe;        // 62   1=syn_sent 2=syn_recv
    __u8 pad;          // 63
    char comm[16];     // 64   bpf_get_current_comm
};

// BTF 定义 map（aya-obj 可直接解析，无需 libbpf 头文件）。
#define __uint(name, val) int (*name)[val]
#define __type(name, val) typeof(val) *name
struct {
    __uint(type, 27);          // BPF_MAP_TYPE_RINGBUF
    __uint(max_entries, 1 << 20);
} events SEC(".maps");

static void *(*bpf_ringbuf_output)(void *ringbuf, void *data, __u64 size, __u64 flags) = (void *)130;
static __u64 (*bpf_get_current_pid_tgid)(void) = (void *)14;
static __u64 (*bpf_get_current_uid_gid)(void) = (void *)15;
static long (*bpf_get_current_comm)(void *buf, __u32 size) = (void *)16;
static __u64 (*bpf_get_current_cgroup_id)(void) = (void *)80;
static long (*bpf_probe_read_kernel)(void *dst, __u32 size, const void *src) = (void *)113;
static __u64 (*bpf_ktime_get_ns)(void) = (void *)5;

// CO-RE 用的最小 sock 视图：只声明会用到的字段名，字段偏移由 aya 在内核 BTF 上解析。
// 布局不必与内核逐字节一致，但成员名必须与内核 BTF 一致（含匿名 union/struct 里的名字）。
struct in6_addr_k {
    __u8 bytes[16];
} __attribute__((preserve_access_index));

struct sock_common_k {
    union {
        __u32 skc_daddr;
        __u32 skc_rcv_saddr;
    };
    union {
        __u16 skc_dport;
        __u16 skc_num;
    };
    __u16 skc_family;
    struct in6_addr_k skc_v6_daddr;
    struct in6_addr_k skc_v6_rcv_saddr;
} __attribute__((preserve_access_index));

struct sock_k {
    struct sock_common_k __sk_common;
} __attribute__((preserve_access_index));

struct bpf_raw_tracepoint_args_k {
    __u64 args[0];
};

SEC("raw_tp/inet_sock_set_state")
int netflow_inet_sock_set_state(struct bpf_raw_tracepoint_args_k *ctx) {
    __u64 sk_ptr = ctx->args[0];
    __s64 oldstate = ctx->args[1];
    __s64 newstate = ctx->args[2];
    (void)oldstate;

    __u8 probe = 0;
    if (newstate == TCP_SYN_SENT) {
        probe = PROBE_SYN_SENT;
    } else if (newstate == TCP_SYN_RECV) {
        probe = PROBE_SYN_RECV;
    } else {
        return 0;
    }

    struct sock_k *sk = (struct sock_k *)sk_ptr;

    __u16 family = 0;
    __u16 sport = 0;
    __u16 dport = 0;
    __u32 d4 = 0;
    __u32 s4 = 0;

    // 所有读内核内存的访问都经 __builtin_preserve_access_index，交给 CO-RE 重定位。
    bpf_probe_read_kernel(&family, sizeof(family),
                          __builtin_preserve_access_index(&sk->__sk_common.skc_family));
    if (family != 2 && family != 10) {
        return 0;
    }
    bpf_probe_read_kernel(&sport, sizeof(sport),
                          __builtin_preserve_access_index(&sk->__sk_common.skc_num));
    bpf_probe_read_kernel(&dport, sizeof(dport),
                          __builtin_preserve_access_index(&sk->__sk_common.skc_dport));

    struct flow_event e = {};
    e.ts_ns = bpf_ktime_get_ns();
    e.family = (__u8)family;
    e.proto = PROTO_TCP;
    e.probe = probe;
    // 内核里 skc_dport 存的是网络字节序（__be16），skc_num 是主机字节序。
    e.sport = sport;
    e.dport = __builtin_bswap16(dport);

    if (family == 2) {
        bpf_probe_read_kernel(&s4, sizeof(s4),
                              __builtin_preserve_access_index(&sk->__sk_common.skc_rcv_saddr));
        bpf_probe_read_kernel(&d4, sizeof(d4),
                              __builtin_preserve_access_index(&sk->__sk_common.skc_daddr));
        __builtin_memcpy(&e.saddr[0], &s4, 4);
        __builtin_memcpy(&e.daddr[0], &d4, 4);
    } else {
        bpf_probe_read_kernel(e.saddr, 16,
                              __builtin_preserve_access_index(&sk->__sk_common.skc_v6_rcv_saddr));
        bpf_probe_read_kernel(e.daddr, 16,
                              __builtin_preserve_access_index(&sk->__sk_common.skc_v6_daddr));
    }

    __u64 pidtgid = bpf_get_current_pid_tgid();
    __u64 uidgid = bpf_get_current_uid_gid();
    e.pid = (__u32)(pidtgid >> 32);
    e.uid = (__u32)uidgid;
    e.cgroup_id = bpf_get_current_cgroup_id();
    bpf_get_current_comm(e.comm, sizeof(e.comm));

    bpf_ringbuf_output(&events, &e, sizeof(e), 0);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
