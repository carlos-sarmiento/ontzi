# Ontzi guest image: the root filesystem of every Ontzi build VM (Kata
# microVM). Its init runs as root (it mounts disks and starts dockerd); the
# login is `build` (uid 2000), a regular user with passwordless sudo and
# the docker group, so work runs as it would on a developer's machine. The
# VM is the isolation boundary, so the arbitrary-uid image rule does not
# apply. Floating tags only.
FROM fedora:latest

# CI may point NPM_CONFIG_REGISTRY at a package cache;
# corepack fetches pnpm through it. A build argument only, so the image keeps
# the public registry.
ARG NPM_CONFIG_REGISTRY=https://registry.npmjs.org/
# CI passes the UTC ISO week (guest-image.yml), so the shared layer cache
# reruns this dnf install, with current Fedora updates, once a week.
ARG PACKAGES_WEEK=
RUN echo "guest packages for week ${PACKAGES_WEEK:-unset}" \
    && dnf -y install --setopt=install_weak_deps=False \
        openssh-server openssh-clients moby-engine docker-compose docker-buildx iptables-nft tini jq sudo \
        golang rust cargo uv nodejs nodejs-corepack \
        git make gcc gcc-c++ tar zstd xz procps-ng iproute util-linux e2fsprogs \
        ca-certificates rsync less which findutils diffutils hostname \
    && dnf clean all \
    && alternatives --set iptables /usr/sbin/iptables-nft \
    && COREPACK_HOME=/usr/local/share/corepack corepack enable pnpm \
    && COREPACK_HOME=/usr/local/share/corepack COREPACK_ENABLE_DOWNLOAD_PROMPT=0 \
        COREPACK_NPM_REGISTRY="${NPM_CONFIG_REGISTRY%/}" corepack prepare pnpm@latest --activate \
    && rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub

COPY sshd_config /etc/ssh/sshd_config
COPY entrypoint.sh /usr/local/sbin/ontzi-guest-init
# Docker: runc without block-I/O weights as the default runtime, and pulls
# through registry-mirror.example.com as on the host (README).
COPY daemon.json /etc/docker/daemon.json
COPY runc-noweight /usr/local/libexec/ontzi/runc-noweight
# The login user owns corepack's cache: pnpm unpacks its native binary
# there on first run (EACCES as build otherwise).
RUN chmod 0644 /etc/ssh/sshd_config /etc/docker/daemon.json \
    && chmod 0755 /usr/local/sbin/ontzi-guest-init /usr/local/libexec/ontzi/runc-noweight \
    && rm -rf /etc/ssh/sshd_config.d && mkdir -p /root/.ssh /etc/ontzi /work /data /var/lib/docker \
    && chmod 0700 /root/.ssh \
    && usermod -p "*" root \
    && groupadd -f docker \
    && useradd --uid 2000 --user-group --create-home --shell /bin/bash --groups docker build \
    && usermod -p "*" build \
    && printf 'build ALL=(ALL) NOPASSWD: ALL\n' >/etc/sudoers.d/build \
    && chmod 0440 /etc/sudoers.d/build && visudo -cf /etc/sudoers.d/build \
    && chown -R build:build /usr/local/share/corepack

# Login sessions get the same environment through sshd SetEnv (sshd_config).
WORKDIR /work
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/sbin/ontzi-guest-init"]
