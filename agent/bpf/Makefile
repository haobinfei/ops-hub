# eBPF 字节码的生成方式。
#
# CI 与开发机（macOS）都没有 bpf 后端 clang / linux headers，所以用 zig 当 C 编译器：
#   pip3 install ziglang
#   Z=$(python3 -c "import ziglang,os;print(os.path.join(os.path.dirname(ziglang.__file__),'zig'))")
#   $Z cc -target bpfel-linux -g -O2 -c netflow.bpf.c -o netflow.bpf.o
#
# netflow.bpf.o 随源码提交：目标机没有编译工具链；CI 只做 Rust 编译，
# 不重编 BPF（见 .github/workflows/ci.yml）。改 netflow.bpf.c 后必须重跑上面的命令
# 并一起提交 .o —— 只改 C 不重编，运行时加载的还是旧字节码。
#
# 校验：aya-obj 能解析出 maps=events、prog=netflow_inet_sock_set_state、
# btf relocs=true（CO-RE 重定位正常）。

ZIG ?= $(shell python3 -c "import ziglang,os;print(os.path.join(os.path.dirname(ziglang.__file__),'zig'))" 2>/dev/null)

netflow.bpf.o: netflow.bpf.c
	@test -n "$(ZIG)" || (echo "缺 ziglang：pip3 install ziglang" && exit 1)
	$(ZIG) cc -target bpfel-linux -g -O2 -c $< -o $@
	@echo "已生成 $@"

.PHONY: clean
clean:
	rm -f netflow.bpf.o
