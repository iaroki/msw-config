FROM registry.fedoraproject.org/fedora:45

RUN dnf install -y sudo ca-certificates curl git procps-ng systemd dbus-daemon dconf glibc-langpack-en \
    && dnf clean all \
    && useradd -m -s /bin/bash tester \
    && echo "tester ALL=(ALL) NOPASSWD:ALL" > /etc/sudoers.d/tester \
    && chmod 0440 /etc/sudoers.d/tester \
    && install -d -o tester -g tester /home/tester/spec /home/tester/spec/layers /home/tester/spec/files

STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
