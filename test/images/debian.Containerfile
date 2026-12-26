FROM docker.io/library/debian:trixie

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
       sudo ca-certificates curl git procps systemd systemd-sysv dbus dbus-user-session dconf-cli locales \
    && rm -rf /var/lib/apt/lists/* \
    && useradd -m -s /bin/bash tester \
    && echo "tester ALL=(ALL) NOPASSWD:ALL" > /etc/sudoers.d/tester \
    && chmod 0440 /etc/sudoers.d/tester \
    && install -d -o tester -g tester /home/tester/spec /home/tester/spec/layers /home/tester/spec/files

STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
