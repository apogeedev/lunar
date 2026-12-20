# A disposable Linux SSH host for lunar's SSH-target QA. See README.md.
# Build context: this directory only (lab.sh passes it). BASE picks the distro.
ARG BASE=debian:bookworm-slim
FROM ${BASE}
ARG DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends openssh-server tmux procps iproute2 iptables ca-certificates bash \
 && rm -rf /var/lib/apt/lists/* \
 # Host keys are made at first start, never baked into the image.
 && rm -f /etc/ssh/ssh_host_* \
 # Ubuntu images ship a uid-1000 "ubuntu" user; the lab user is the only login.
 && if id ubuntu >/dev/null 2>&1; then userdel --remove ubuntu; fi \
 && useradd --create-home --shell /bin/bash --uid 1000 lunar \
 # No usable password, but not locked: sshd without PAM refuses a locked ("!") account.
 && usermod --password '*' lunar \
 && install -d -o lunar -g lunar -m 0700 /home/lunar/.ssh
COPY sshd_config /etc/ssh/sshd_config
COPY entrypoint.sh /usr/local/sbin/lab-entrypoint
COPY lab-agent /usr/local/bin/lab-agent
RUN chmod 0755 /usr/local/sbin/lab-entrypoint /usr/local/bin/lab-agent
EXPOSE 22
ENTRYPOINT ["/usr/local/sbin/lab-entrypoint"]
