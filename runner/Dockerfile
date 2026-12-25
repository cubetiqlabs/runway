FROM ghcr.io/actions/actions-runner:latest

LABEL org.opencontainers.image.source="https://github.com/cubetiqlabs/runway" \
      org.opencontainers.image.description="Batteries-included GitHub Actions runner for Runway (Docker CLI, Compose v2, Buildx, Node.js 24, Rust/rustup, kubectl, helm, make, build-essential, gh, jq)" \
      org.opencontainers.image.licenses="MIT"

USER root

ENV DEBIAN_FRONTEND=noninteractive \
    CI=true \
    DOCKER_BUILDKIT=1 \
    COMPOSE_DOCKER_CLI_BUILD=1 \
    RUNNER_TOOL_CACHE=/opt/hostedtoolcache \
    AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache \
    RUSTUP_HOME=/home/runner/.rustup \
    CARGO_HOME=/home/runner/.cargo \
    PATH="/home/runner/.cargo/bin:${PATH}"

RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      gnupg \
      lsb-release \
      build-essential \
      pkg-config \
      libssl-dev \
      git \
      git-lfs \
      jq \
      zip \
      unzip \
      tar \
      gzip \
      xz-utils \
      zstd \
      rsync \
      openssh-client \
      python3 \
      python3-pip \
      postgresql-client \
      wget \
      file \
      patch \
      ccache \
      pigz \
      ninja-build \
      lld; \
    install -m 0755 -d /etc/apt/keyrings; \
    curl -fsSL https://download.docker.com/linux/ubuntu/gpg | gpg --dearmor -o /etc/apt/keyrings/docker.gpg; \
    chmod a+r /etc/apt/keyrings/docker.gpg; \
    . /etc/os-release; \
    echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu ${VERSION_CODENAME} stable" > /etc/apt/sources.list.d/docker.list; \
    curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg -o /etc/apt/keyrings/githubcli-archive-keyring.gpg; \
    chmod a+r /etc/apt/keyrings/githubcli-archive-keyring.gpg; \
    echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" > /etc/apt/sources.list.d/github-cli.list; \
    curl -fsSL https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key | gpg --dearmor -o /etc/apt/keyrings/nodesource.gpg; \
    chmod a+r /etc/apt/keyrings/nodesource.gpg; \
    echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_24.x nodistro main" > /etc/apt/sources.list.d/nodesource.list; \
    apt-get update; \
    apt-get install -y --no-install-recommends \
      docker-ce-cli \
      docker-buildx-plugin \
      docker-compose-plugin \
      gh \
      nodejs; \
    mkdir -p /opt/hostedtoolcache /home/runner/_work /home/runner/_work/_temp /home/runner/_work/_tool /home/runner/_work/_actions /runway-cache; \
    chown -R runner:runner /opt/hostedtoolcache /home/runner/_work /runway-cache; \
    chmod 0775 /opt/hostedtoolcache /home/runner/_work /home/runner/_work/_temp /home/runner/_work/_tool /home/runner/_work/_actions /runway-cache; \
    git lfs install --system; \
    make --version; \
    node --version; \
    npm --version; \
    docker --version; \
    docker compose version; \
    docker buildx version; \
    gh --version; \
    jq --version; \
    psql --version; \
    rm -rf /var/lib/apt/lists/*

RUN set -eux; \
    arch="$(dpkg --print-architecture)"; \
    tmp="$(mktemp -d)"; \
    trap 'rm -rf "$tmp"' EXIT; \
    cd "$tmp"; \
    KUBECTL_VER="$(curl -fsSL https://dl.k8s.io/release/stable.txt)"; \
    curl -fsSLo kubectl "https://dl.k8s.io/release/${KUBECTL_VER}/bin/linux/${arch}/kubectl"; \
    curl -fsSLo kubectl.sha256 "https://dl.k8s.io/release/${KUBECTL_VER}/bin/linux/${arch}/kubectl.sha256"; \
    echo "$(cat kubectl.sha256)  kubectl" | sha256sum --check; \
    install -m 0755 kubectl /usr/local/bin/kubectl; \
    HELM_VER="$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/helm/helm/releases/latest | awk -F/ '{print $NF}')"; \
    HELM_TGZ="helm-${HELM_VER}-linux-${arch}.tar.gz"; \
    curl -fsSLo "${HELM_TGZ}" "https://get.helm.sh/${HELM_TGZ}"; \
    curl -fsSLo "${HELM_TGZ}.sha256sum" "https://get.helm.sh/${HELM_TGZ}.sha256sum"; \
    sha256sum --check "${HELM_TGZ}.sha256sum"; \
    tar -xzf "${HELM_TGZ}" "linux-${arch}/helm"; \
    install -m 0755 "linux-${arch}/helm" /usr/local/bin/helm; \
    kubectl version --client; \
    helm version

COPY --chmod=0755 portfwd.py /usr/local/bin/runway-portfwd
RUN python3 -m py_compile /usr/local/bin/runway-portfwd

USER runner
WORKDIR /home/runner

RUN set -eux; \
    curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs | sh -s -- \
      -y \
      --no-modify-path \
      --profile minimal \
      --default-toolchain stable \
      -c rustfmt \
      -c clippy; \
    rustup --version; \
    rustup show active-toolchain; \
    rustc --version; \
    cargo --version; \
    rustfmt --version; \
    cargo clippy --version

USER root
RUN set -eux; \
    for bin in /home/runner/.cargo/bin/*; do \
      [ -x "$bin" ] && ln -sf "$bin" "/usr/local/bin/$(basename "$bin")"; \
    done

USER runner
WORKDIR /home/runner
RUN env -i HOME=/home/runner PATH=/usr/local/bin:/usr/bin:/bin sh -c 'rustup show active-toolchain && kubectl version --client && helm version'
