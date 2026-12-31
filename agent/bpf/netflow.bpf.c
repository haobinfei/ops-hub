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
//   边方向统一为「发起方 → 接收方」（入向时源/目的在 BPF 里交换，见事件赋值处）。
// 去重与归属交给用户态按四元组聚合，内核里只做最小拷贝。
//
// **为什么不用 CO-RE**：v1 用手写 sock 视图 + preserve_access_index，aya-obj 的
// field reloc 要按访问路径在目标内核 BTF 里逐级匹配成员名/类型；视图里的匿名
// union 形状与内核真实 sock_common（addrpair/hash/portpair 三层 union + CONFIG 差异）
// 对不上时，aya-obj 会把指令 **poison 成 call 0xBAD2310**，verifier 报
// invalid func —— 且本地没有内核 BTF，无法迭代调平。
// 改为硬编码偏移：sock_common 开头的 addrpair(0)/hash(8)/portpair(12)/family(16)
// 从 Linux 2.6 至 6.x 从未变过，是内核 ABI 最稳定的区域，不依赖任何 CONFIG；
// 读出的 family 不是 AF_INET 就丢弃 —— 将来布局若漂移，表现为丢事件而不是假数据。
//
// IPv6 暂不采：skc_v6_daddr 的偏移依赖 CONFIG_IPV6 下的完整 sock_common 布局，
// 无法在本地验证，等拓扑跑起来后用目标内核的 vmlinux.h 再补（内部服务调用目前
// 基本是 IPv4 pod 网段）。
//
// UDP/DNS 暂不采：udp_sendmsg 是每包触发的热路径，和 tcp 的「每连接一次」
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
    AF_INET = 2,
};

enum {
    PROBE_SYN_SENT = 1,
    PROBE_SYN_RECV = 2,
};

enum {
    PROTO_TCP = 6,
    PROTO_UDP = 17,
};

// struct sock 的第一个成员是 struct sock_common __sk_common（offset 0），
// 以下偏移都相对 sock 指针。这几个字段 2.6 → 6.x 布局从未变化。
//
// ⚠️ daddr/rcv_saddr 的顺序极易写反（v1 真机数据抓到过）：skc_addrpair 的
// 低 32 位（offset 0）是 **skc_daddr（对端地址）**，offset 4 才是 skc_rcv_saddr
// （本机地址）——内核 struct 成员顺序就是 daddr 在前。
//
// 另一个重要语义：skc_daddr 记录的是应用 connect() 的**原始目标** ——
// iptables/ipvs 的 DNAT 发生在 conntrack 层，不改 socket。所以出向边看到的
// dst 是 Service ClusterIP（应用直连 Pod 时才是 Pod IP）：拓扑的「边指向
// Service」在采集层就天然成立。
#define SKC_OFF_DADDR    0   // __be32（网络序；对端地址，addrpair 低 32 位）
#define SKC_OFF_RCV_SADDR 4  // __be32（本机地址）
#define SKC_OFF_DPORT    12  // __be16（网络序；portpair 低 32 位的高 16 位）
#define SKC_OFF_NUM      14  // __u16（主机字节序）
#define SKC_OFF_FAMILY   16  // __u16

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

    __u8 *sk = (__u8 *)sk_ptr;

    __u16 family = 0;
    __u16 sport = 0;
    __u16 dport = 0;
    __u32 d4 = 0;
    __u32 s4 = 0;

    // 内核内存一律走 probe_read_kernel（raw_tp ctx 里的 sock 指针是裸内核地址）。
    // family 先读先验：偏移若漂移，事件被丢弃而不是发假数据。
    bpf_probe_read_kernel(&family, sizeof(family), sk + SKC_OFF_FAMILY);
    if (family != AF_INET) {
        return 0; // IPv6 暂不采，见文件头
    }
    bpf_probe_read_kernel(&sport, sizeof(sport), sk + SKC_OFF_NUM);
    bpf_probe_read_kernel(&dport, sizeof(dport), sk + SKC_OFF_DPORT);
    bpf_probe_read_kernel(&s4, sizeof(s4), sk + SKC_OFF_RCV_SADDR);
    bpf_probe_read_kernel(&d4, sizeof(d4), sk + SKC_OFF_DADDR);

    struct flow_event e = {};
    e.ts_ns = bpf_ktime_get_ns();
    e.family = (__u8)family;
    e.proto = PROTO_TCP;
    e.probe = probe;

    // 统一边语义：src = 发起方（客户端），dst = 接收方（服务端）。
    // 两个状态的 sock 字段角色是**镜像**的，不能共用同一套映射（v1 入向因此反向）：
    //   SYN_SENT（客户端 socket）: rcv_saddr/num = 本机（发起方），daddr/dport = 对端（服务端）
    //   SYN_RECV（服务端 socket）: rcv_saddr/num = 本机（服务端），daddr/dport = 对端（客户端）
    // skc_dport 是网络字节序（__be16），skc_num 是主机字节序。
    if (probe == PROBE_SYN_SENT) {
        e.sport = sport;                     // 本机临时端口
        e.dport = __builtin_bswap16(dport);  // 服务端口
        __builtin_memcpy(&e.saddr[0], &s4, 4);
        __builtin_memcpy(&e.daddr[0], &d4, 4);
    } else {
        // 入向：发起方（客户端）在对端字段里，接收方（服务端）在本机字段里
        e.sport = __builtin_bswap16(dport);  // 客户端源端口
        e.dport = sport;                     // 服务端监听端口
        __builtin_memcpy(&e.saddr[0], &d4, 4);
        __builtin_memcpy(&e.daddr[0], &s4, 4);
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
