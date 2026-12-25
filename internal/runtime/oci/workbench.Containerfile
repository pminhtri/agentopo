# The default sandbox image: common development tools, an SSH server for `agentopo open`, and a user with sudo.
# Everything in it belongs to the agent, so it contains no secrets and no agentopo code.
FROM docker.io/library/ubuntu:24.04@sha256:541f4bc68ba6724c7bbf055e3f8e9fd1be134f690a5521a22e7904249ed82f09
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install --yes --no-install-recommends \
      build-essential ca-certificates curl file git jq less openssh-server procps python3 python3-venv ripgrep sudo unzip xz-utils \
 && rm -rf /var/lib/apt/lists/* /etc/ssh/ssh_host_* \
 && userdel --remove ubuntu \
 && useradd --create-home --shell /bin/bash --uid 1000 agent \
 && echo 'agent ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/agent \
 && chmod 0440 /etc/sudoers.d/agent
ENV LANG=C.UTF-8
USER agent
