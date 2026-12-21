FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
        build-essential ca-certificates curl iproute2 libcap-ng-dev libmnl-dev libnetfilter-conntrack-dev \
        libnftnl-dev nftables pkg-config util-linux uuid-dev
WORKDIR /src
RUN curl --retry 2 -fsSLo miniupnpd.tar.gz https://miniupnp.tuxfamily.org/files/miniupnpd-2.3.9.tar.gz && \
    echo '66cb3c3d697ab2bb3a61d3c48628166d6ba328d7c2dbeb95898fdf2a3202af7b  miniupnpd.tar.gz' | sha256sum -c - && \
    tar xzf miniupnpd.tar.gz --strip-components=1 && \
    ./configure --ipv6 --igd2 --strict --firewall=nftables --disable-tests && make -j2 miniupnpd
