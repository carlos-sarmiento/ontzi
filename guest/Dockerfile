# Ontzi guest image: the root filesystem of every Ontzi build VM (Kata
# microVM). It runs as root by design (implementation plan: guest login is
# root; the VM is the isolation boundary), so the arbitrary-uid image rule
# does not apply. Floating tags only.
FROM fedora:latest

RUN dnf -y install --setopt=install_weak_deps=False \
        openssh-server openssh-clients moby-engine docker-compose docker-buildx iptables-nft tini \
        golang rust cargo uv nodejs nodejs-corepack \
        git make gcc gcc-c++ tar zstd xz procps-ng iproute util-linux e2fsprogs \
        ca-certificates rsync less which findutils diffutils hostname \
    && dnf clean all \
    && alternatives --set iptables /usr/sbin/iptables-nft \
    && COREPACK_HOME=/usr/local/share/corepack corepack enable pnpm \
    && COREPACK_HOME=/usr/local/share/corepack COREPACK_ENABLE_DOWNLOAD_PROMPT=0 corepack prepare pnpm@latest --activate \
    && chmod -R a+rX /usr/local/share/corepack \
    && rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub

COPY sshd_config /etc/ssh/sshd_config
COPY entrypoint.sh /usr/local/sbin/ontzi-guest-init
RUN chmod 0644 /etc/ssh/sshd_config && chmod 0755 /usr/local/sbin/ontzi-guest-init \
    && rm -rf /etc/ssh/sshd_config.d && mkdir -p /root/.ssh /work /data /var/lib/docker \
    && chmod 0700 /root/.ssh \
    && usermod -p "*" root

# Login sessions get the same environment through sshd SetEnv (sshd_config).
WORKDIR /work
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/sbin/ontzi-guest-init"]
