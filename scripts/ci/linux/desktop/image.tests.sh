#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "$0")" && pwd -P)"
# shellcheck source=image.sh
source "$script_dir/image.sh"

fail() {
  echo "linux desktop container contract: $*" >&2
  exit 1
}

assert_eq() {
  local label="$1" actual="$2" expected="$3"
  [[ "$actual" == "$expected" ]] || fail "$label: expected '$expected', got '$actual'"
}

assert_contains() {
  local label="$1" haystack="$2" needle="$3"
  if ! grep -Fq -- "$needle" <<< "$haystack"; then
    fail "$label: expected output to contain '$needle', got: $haystack"
  fi
}

assert_not_contains() {
  local label="$1" haystack="$2" needle="$3"
  if grep -Fq -- "$needle" <<< "$haystack"; then
    fail "$label: did not expect output to contain '$needle', got: $haystack"
  fi
}

# 1. Loopback proxy detection covers HTTP, SOCKS5, IPv6, and host-only forms.
for url in \
  "http://127.0.0.1:7890" \
  "socks5://127.0.0.1:7890" \
  "socks5h://localhost:1080" \
  "http://[::1]:7890" \
  "socks5://user:pass@[::1]:1080/" \
  "http://0.0.0.0:7890" \
  "socks5://::1" \
  "127.0.0.2:8080"; do
  is_loopback_proxy_url "$url" || fail "expected loopback match for $url"
done

for url in \
  "http://192.168.1.10:7890" \
  "socks5://proxy.internal:1080" \
  "http://10.0.0.2:3128"; do
  if is_loopback_proxy_url "$url"; then
    fail "did not expect loopback match for $url"
  fi
done

# 2. Explicit host-network flag parsing and fail-fast rejection of invalid values.
(
  unset WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK
  assert_eq "unset host network" "$(resolve_linux_desktop_docker_host_network)" "0"
  for off_val in "" 0 false FALSE no NO; do
    WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK="$off_val"
    assert_eq "disabled host network ($off_val)" "$(resolve_linux_desktop_docker_host_network)" "0"
  done
  for on_val in 1 true TRUE yes YES; do
    WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK="$on_val"
    assert_eq "enabled host network ($on_val)" "$(resolve_linux_desktop_docker_host_network)" "1"
  done
  status=0
  err=""
  WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK="bridge"
  err="$(resolve_linux_desktop_docker_host_network 2>&1 >/dev/null)" || status=$?
  assert_eq "invalid host network exit" "$status" "2"
  assert_contains "invalid host network error" "$err" "Invalid WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK: bridge"
)

# 3. Default bridge mode skips loopback HTTP/HTTPS/ALL_PROXY with hint and forwards non-loopback proxies.
(
  unset WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy NO_PROXY no_proxy
  export HTTP_PROXY="http://127.0.0.1:7890"
  export ALL_PROXY="socks5://localhost:1080"
  export all_proxy="socks5h://[::1]:1080"
  export HTTPS_PROXY="http://192.168.1.5:7890"
  export NO_PROXY="localhost,127.0.0.1"

  args=()
  stderr_file="$(mktemp)"
  trap 'rm -f -- "$stderr_file"' EXIT
  append_docker_network_args args 2>>"$stderr_file"
  append_docker_proxy_args -e args 2>>"$stderr_file"
  joined="$(printf '%s\n' "${args[@]}")"
  stderr_text="$(cat "$stderr_file")"

  assert_not_contains "bridge omits host network" "$joined" "--network=host"
  assert_not_contains "bridge skips HTTP_PROXY loopback" "$joined" "HTTP_PROXY="
  assert_not_contains "bridge skips ALL_PROXY loopback" "$joined" "ALL_PROXY="
  assert_not_contains "bridge skips all_proxy loopback" "$joined" "all_proxy="
  assert_contains "bridge forwards non-loopback HTTPS_PROXY" "$joined" "HTTPS_PROXY=http://192.168.1.5:7890"
  assert_contains "bridge forwards NO_PROXY" "$joined" "NO_PROXY=localhost,127.0.0.1"
  assert_contains "bridge logs ALL_PROXY skip" "$stderr_text" "var=ALL_PROXY"
  assert_contains "bridge logs opt-in hint" "$stderr_text" 'hint="set WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK=1 to use host loopback proxy"'
)

# 4. Explicit host-network opt-in passes --network=host and forwards loopback proxies including ALL_PROXY.
(
  unset HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy NO_PROXY no_proxy
  export WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK="1"
  export HTTP_PROXY="http://127.0.0.1:7890"
  export ALL_PROXY="socks5://127.0.0.1:7890"
  export all_proxy="socks5://[::1]:7890"
  export no_proxy="localhost"

  args=()
  stderr_file="$(mktemp)"
  trap 'rm -f -- "$stderr_file"' EXIT
  append_docker_network_args args 2>>"$stderr_file"
  append_docker_proxy_args --build-arg args 2>>"$stderr_file"
  joined="$(printf '%s\n' "${args[@]}")"
  stderr_text="$(cat "$stderr_file")"

  assert_contains "host mode adds --network=host" "$joined" "--network=host"
  assert_contains "host mode forwards HTTP_PROXY" "$joined" "HTTP_PROXY=http://127.0.0.1:7890"
  assert_contains "host mode forwards ALL_PROXY" "$joined" "ALL_PROXY=socks5://127.0.0.1:7890"
  assert_contains "host mode forwards all_proxy" "$joined" "all_proxy=socks5://[::1]:7890"
  assert_contains "host mode forwards no_proxy" "$joined" "no_proxy=localhost"
  assert_eq "host mode emits no skip warnings" "$stderr_text" ""
)

# 5. ensure_linux_desktop_build_image wires --network=host and ALL_PROXY to `docker build`
# and rejects invalid host-network values even when the image already exists.
(
  unset WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy NO_PROXY no_proxy
  export ALL_PROXY="socks5://127.0.0.1:7890"
  export HTTPS_PROXY="http://192.168.1.5:7890"

  docker_log="$(mktemp)"
  stderr_file="$(mktemp)"
  trap 'rm -f -- "$docker_log" "$stderr_file"' EXIT
  docker() {
    if [[ "${1:-}" == "image" && "${2:-}" == "inspect" ]]; then
      return 1
    fi
    printf '%s\n' "$@" > "$docker_log"
  }

  out="$(ensure_linux_desktop_build_image "windshare-test:amd64" "amd64" "$script_dir/build.Dockerfile" 2>"$stderr_file")"
  captured="$(cat "$docker_log")"
  stderr_text="$(cat "$stderr_file")"
  assert_contains "bridge build logs host_network=0" "$out" "host_network=0"
  assert_not_contains "bridge build omits --network=host" "$captured" "--network=host"
  assert_not_contains "bridge build skips loopback ALL_PROXY" "$captured" "ALL_PROXY="
  assert_contains "bridge build forwards non-loopback HTTPS_PROXY" "$captured" "HTTPS_PROXY=http://192.168.1.5:7890"
  assert_contains "bridge build logs host-network hint" "$stderr_text" "WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK=1"

  export WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK="1"
  out="$(ensure_linux_desktop_build_image "windshare-test:amd64" "amd64" "$script_dir/build.Dockerfile" 2>"$stderr_file")"
  captured="$(cat "$docker_log")"
  stderr_text="$(cat "$stderr_file")"
  assert_contains "host build logs host_network=1" "$out" "host_network=1"
  assert_contains "host build passes --network=host" "$captured" "--network=host"
  assert_contains "host build passes ALL_PROXY build-arg" "$captured" "ALL_PROXY=socks5://127.0.0.1:7890"
  assert_eq "host build emits no skip warnings" "$stderr_text" ""

  docker() {
    return 0
  }
  status=0
  WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK="invalid"
  ensure_linux_desktop_build_image "windshare-test:amd64" "amd64" "$script_dir/build.Dockerfile" >/dev/null 2>&1 || status=$?
  assert_eq "cached image still rejects invalid host network" "$status" "2"
)

# 6. run-in-container.sh preserves GOSUMDB from `go env` in normal mode, forwards explicit
# GOSUMDB once, respects --clean-room, and wires host-network + ALL_PROXY to `docker run`.
(
  tmp_root="$(mktemp -d)"
  trap 'rm -rf -- "$tmp_root"' EXIT
  stub_bin="$tmp_root/bin"
  fake_go="$tmp_root/goroot"
  fake_rustup="$tmp_root/rustup"
  fake_cargo_home="$tmp_root/cargo"
  capture_file="$tmp_root/docker-args.txt"
  mkdir -p "$stub_bin" "$fake_go/bin" "$fake_rustup/toolchains/stable/bin" "$fake_cargo_home" "$tmp_root/go-mod" "$tmp_root/go-build" "$tmp_root/tmp"

  cat > "$stub_bin/uname" <<'EOF'
#!/usr/bin/env bash
case "${1:-}" in
  -s) echo Linux ;;
  -m) echo x86_64 ;;
  *) echo Linux ;;
esac
EOF

  cat > "$fake_go/bin/go" <<EOF
#!/usr/bin/env bash
if [[ "\${1:-}" == "env" ]]; then
  case "\${2:-}" in
    GOROOT) echo "$fake_go" ;;
    GOMODCACHE) echo "$tmp_root/go-mod" ;;
    GOCACHE) echo "$tmp_root/go-build" ;;
    GOPROXY) echo "https://goproxy.cn,direct" ;;
    GOSUMDB) echo "sum.golang.google.cn" ;;
    GONOSUMDB) echo "" ;;
    GOPRIVATE) echo "" ;;
    *) echo "" ;;
  esac
  exit 0
fi
exit 0
EOF
  cp "$fake_go/bin/go" "$stub_bin/go"

  cat > "$stub_bin/node" <<EOF
#!/usr/bin/env bash
echo "$stub_bin/node"
EOF

  cat > "$fake_rustup/toolchains/stable/bin/cargo" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF

  cat > "$stub_bin/rustup" <<EOF
#!/usr/bin/env bash
if [[ "\${1:-}" == "show" && "\${2:-}" == "home" ]]; then
  echo "$fake_rustup"
  exit 0
fi
if [[ "\${1:-}" == "+stable" && "\${2:-}" == "which" && "\${3:-}" == "cargo" ]]; then
  echo "$fake_rustup/toolchains/stable/bin/cargo"
  exit 0
fi
exit 1
EOF

  cat > "$stub_bin/docker" <<EOF
#!/usr/bin/env bash
if [[ "\${1:-}" == "image" && "\${2:-}" == "inspect" ]]; then
  exit 0
fi
printf '%s\n' "\$@" > "$capture_file"
EOF

  chmod 0755 "$stub_bin/uname" "$stub_bin/go" "$fake_go/bin/go" "$stub_bin/node" "$stub_bin/rustup" "$fake_rustup/toolchains/stable/bin/cargo" "$stub_bin/docker"

  export PATH="$stub_bin:$PATH"
  export CARGO_HOME="$fake_cargo_home"
  export RUNNER_TEMP="$tmp_root/tmp"
  unset GOENV GOPROXY GOSUMDB GONOSUMDB GOPRIVATE
  unset HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy NO_PROXY no_proxy
  unset WINDSHARE_LINUX_DESKTOP_CLEAN_ROOM WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK

  # 6a. Normal mode with default bridge network preserves `go env` GOSUMDB and skips loopback ALL_PROXY.
  : > "$capture_file"
  stdout_text="$(ALL_PROXY="socks5://127.0.0.1:7890" bash "$script_dir/run-in-container.sh" echo ok 2>"$tmp_root/stderr.txt")"
  captured="$(cat "$capture_file")"
  stderr_text="$(cat "$tmp_root/stderr.txt")"
  assert_contains "normal default logs host_network=0" "$stdout_text" "host_network=0"
  assert_contains "normal default preserves go env GOSUMDB" "$captured" "GOSUMDB=sum.golang.google.cn"
  assert_contains "normal default preserves go env GOPROXY" "$captured" "GOPROXY=https://goproxy.cn,direct"
  assert_not_contains "normal default omits --network=host" "$captured" "--network=host"
  assert_not_contains "normal default skips loopback ALL_PROXY" "$captured" "ALL_PROXY="
  assert_contains "normal default prints host-network hint" "$stderr_text" "WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK=1"

  # 6b. Normal mode with explicit GOSUMDB and host network forwards GOSUMDB once and enables loopback proxy.
  : > "$capture_file"
  stdout_text="$(GOSUMDB="off" ALL_PROXY="socks5://127.0.0.1:7890" WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK="1" bash "$script_dir/run-in-container.sh" echo ok 2>"$tmp_root/stderr.txt")"
  captured="$(cat "$capture_file")"
  stderr_text="$(cat "$tmp_root/stderr.txt")"
  assert_contains "normal host logs host_network=1" "$stdout_text" "host_network=1"
  assert_contains "normal host forwards explicit GOSUMDB" "$captured" "GOSUMDB=off"
  assert_not_contains "normal host does not duplicate go env GOSUMDB" "$captured" "GOSUMDB=sum.golang.google.cn"
  assert_eq "normal host forwards GOSUMDB once" "$(grep -Fc 'GOSUMDB=' <<< "$captured")" "1"
  assert_contains "normal host passes --network=host" "$captured" "--network=host"
  assert_contains "normal host forwards loopback ALL_PROXY" "$captured" "ALL_PROXY=socks5://127.0.0.1:7890"
  assert_eq "normal host emits no stderr warnings" "$stderr_text" ""

  # 6c. Clean-room ignores `go env` GOSUMDB when unset, but forwards explicit GOSUMDB override.
  : > "$capture_file"
  bash "$script_dir/run-in-container.sh" --clean-room echo ok >/dev/null
  captured="$(cat "$capture_file")"
  assert_contains "clean-room forces GOENV=off" "$captured" "GOENV=off"
  assert_not_contains "clean-room skips go env GOSUMDB" "$captured" "GOSUMDB="

  : > "$capture_file"
  GOSUMDB="sum.golang.google.cn" bash "$script_dir/run-in-container.sh" --clean-room echo ok >/dev/null
  captured="$(cat "$capture_file")"
  assert_contains "clean-room forwards explicit GOSUMDB" "$captured" "GOSUMDB=sum.golang.google.cn"

  # 6d. Cargo mirror/registry and safe network variables are forwarded without leaking host
  # paths, linkers, wrappers, or tokens; CARGO_HTTP_PROXY follows the same loopback rules.
  : > "$capture_file"
  CARGO_SOURCE_CRATES_IO_REPLACE_WITH="rsproxy-sparse" \
    CARGO_SOURCE_USTC_REGISTRY="sparse+https://mirrors.ustc.edu.cn/crates.io-index/" \
    CARGO_REGISTRIES_RSPROXY_SPARSE_INDEX="sparse+https://rsproxy.cn/index/" \
    CARGO_REGISTRIES_CRATES_IO_PROTOCOL="sparse" \
    CARGO_REGISTRIES_EMPTY_INDEX="" \
    CARGO_NET_GIT_FETCH_WITH_CLI="true" \
    CARGO_NET_RETRY="5" \
    CARGO_HTTP_TIMEOUT="60" \
    CARGO_HTTP_PROXY="http://127.0.0.1:7890" \
    CARGO_SOURCE_VENDOR_DIRECTORY="/host/vendor" \
    CARGO_REGISTRIES_PRIVATE_TOKEN="secret-token" \
    CARGO_HTTP_CAINFO="/host/ca.pem" \
    CARGO_BUILD_RUSTC_WRAPPER="/usr/bin/sccache" \
    CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_LINKER="mold" \
    bash "$script_dir/run-in-container.sh" echo ok >/dev/null 2>"$tmp_root/stderr.txt"
  captured="$(cat "$capture_file")"
  stderr_text="$(cat "$tmp_root/stderr.txt")"
  assert_contains "forwards CARGO_SOURCE_*_REPLACE_WITH" "$captured" "CARGO_SOURCE_CRATES_IO_REPLACE_WITH=rsproxy-sparse"
  assert_contains "forwards CARGO_SOURCE_*_REGISTRY" "$captured" "CARGO_SOURCE_USTC_REGISTRY=sparse+https://mirrors.ustc.edu.cn/crates.io-index/"
  assert_contains "forwards CARGO_REGISTRIES_*_INDEX" "$captured" "CARGO_REGISTRIES_RSPROXY_SPARSE_INDEX=sparse+https://rsproxy.cn/index/"
  assert_contains "forwards CARGO_REGISTRIES_*_PROTOCOL" "$captured" "CARGO_REGISTRIES_CRATES_IO_PROTOCOL=sparse"
  assert_not_contains "skips empty Cargo mirror var" "$captured" "CARGO_REGISTRIES_EMPTY_INDEX="
  assert_contains "forwards CARGO_NET_GIT_FETCH_WITH_CLI" "$captured" "CARGO_NET_GIT_FETCH_WITH_CLI=true"
  assert_contains "forwards CARGO_NET_RETRY" "$captured" "CARGO_NET_RETRY=5"
  assert_contains "forwards CARGO_HTTP_TIMEOUT" "$captured" "CARGO_HTTP_TIMEOUT=60"
  assert_not_contains "skips loopback CARGO_HTTP_PROXY in bridge" "$captured" "CARGO_HTTP_PROXY="
  assert_contains "logs loopback CARGO_HTTP_PROXY skip" "$stderr_text" "var=CARGO_HTTP_PROXY"
  assert_not_contains "isolates host CARGO_SOURCE_*_DIRECTORY" "$captured" "CARGO_SOURCE_VENDOR_DIRECTORY="
  assert_not_contains "isolates CARGO_REGISTRIES_*_TOKEN" "$captured" "CARGO_REGISTRIES_PRIVATE_TOKEN="
  assert_not_contains "isolates host CARGO_HTTP_CAINFO" "$captured" "CARGO_HTTP_CAINFO="
  assert_not_contains "isolates host CARGO_BUILD_RUSTC_WRAPPER" "$captured" "CARGO_BUILD_RUSTC_WRAPPER="
  assert_not_contains "isolates host linker" "$captured" "CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_LINKER="

  : > "$capture_file"
  CARGO_HTTP_PROXY="http://127.0.0.1:7890" \
    WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK="1" \
    bash "$script_dir/run-in-container.sh" echo ok >/dev/null 2>"$tmp_root/stderr.txt"
  captured="$(cat "$capture_file")"
  stderr_text="$(cat "$tmp_root/stderr.txt")"
  assert_contains "forwards loopback CARGO_HTTP_PROXY in host network" "$captured" "CARGO_HTTP_PROXY=http://127.0.0.1:7890"
  assert_eq "host network CARGO_HTTP_PROXY emits no warnings" "$stderr_text" ""

  : > "$capture_file"
  CARGO_HTTP_PROXY="http://192.168.1.5:7890" \
    bash "$script_dir/run-in-container.sh" echo ok >/dev/null 2>"$tmp_root/stderr.txt"
  captured="$(cat "$capture_file")"
  assert_contains "forwards non-loopback CARGO_HTTP_PROXY in bridge" "$captured" "CARGO_HTTP_PROXY=http://192.168.1.5:7890"

  # 6e. Missing host toolchains fail fast before invoking docker build/inspect.
  docker_called="$tmp_root/docker-called"
  cat > "$stub_bin/docker" <<EOF
#!/usr/bin/env bash
touch "$docker_called"
exit 99
EOF
  chmod 0755 "$stub_bin/docker"
  status=0
  err="$(WINDSHARE_LINUX_DESKTOP_NODE_BIN="$tmp_root/does-not-exist" bash "$script_dir/run-in-container.sh" echo ok 2>&1 >/dev/null)" || status=$?
  assert_eq "missing node fails fast with exit 1" "$status" "1"
  assert_contains "missing node error message" "$err" "Could not resolve host node executable"
  if [[ -e "$docker_called" ]]; then
    fail "expected host toolchain validation to fail before invoking docker"
  fi
)

# 7. Both container entry scripts reject invalid WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK fast with exit 2.
(
  status=0
  err="$(WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK=bridge bash "$script_dir/run-in-container.sh" echo ok 2>&1 >/dev/null)" || status=$?
  assert_eq "run-in-container invalid host network exit" "$status" "2"
  assert_contains "run-in-container invalid host network message" "$err" "Invalid WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK: bridge"

  assets_tmp="$(mktemp -d)"
  trap 'rm -rf -- "$assets_tmp"' EXIT
  status=0
  err="$(WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK=bridge bash "$script_dir/smoke-installer.sh" --assets-dir "$assets_tmp" --arch amd64 --channel development --profile debug 2>&1 >/dev/null)" || status=$?
  assert_eq "smoke-installer invalid host network exit" "$status" "2"
  assert_contains "smoke-installer invalid host network message" "$err" "Invalid WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK: bridge"
)

echo "linux desktop container contract: PASS"
