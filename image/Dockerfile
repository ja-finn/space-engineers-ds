# Single, pinned, multi-stage image: Wine 11 + .NET 4.8 + steamcmd + Xvfb + the Go supervisor/web UI.
# Build context = repo root:  docker build -f image/Dockerfile -t sedsd .
#
# Pins (bump deliberately):
#   base image   debian:trixie-slim @ digest
#   Wine         winehq-stable 11.0.0.0~trixie-1 (WineHQ keeps old versions in its apt repo)
#   winetricks   git tag 20260125, sha256-checked
#   .NET         winetricks dotnet48 (winetricks verifies the Microsoft installer checksums itself)
# Not pinnable: steamcmd (self-updating) and the SE DS (steam app 298740, installed at runtime into the /ds volume).

ARG BASE=debian:trixie-slim@sha256:353279db7fe205451ab3aaf24621c31ce51c344b72fc8a1e9e8003dc03833747

# ---------- wine: Wine itself ----------
# Recommends must stay: a trial with --no-install-recommends (even adding back the obvious libs) left Wine without a working RpcSs service.
FROM ${BASE} AS wine
ARG DEBIAN_FRONTEND=noninteractive
ARG WINE_VERSION=11.0.0.0~trixie-1
RUN dpkg --add-architecture i386 \
 && apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl gnupg xvfb xauth cabextract unzip procps \
 && mkdir -pm755 /etc/apt/keyrings \
 && curl -fsSL https://dl.winehq.org/wine-builds/winehq.key -o /etc/apt/keyrings/winehq-archive.key \
 && curl -fsSL -o /etc/apt/sources.list.d/winehq-trixie.sources https://dl.winehq.org/wine-builds/debian/dists/trixie/winehq-trixie.sources \
 && apt-get update \
 && apt-get install -y --install-recommends \
      winehq-stable=${WINE_VERSION} wine-stable=${WINE_VERSION} \
      wine-stable-amd64=${WINE_VERSION} wine-stable-i386=${WINE_VERSION} \
 && rm -rf /var/lib/apt/lists/*

# ---------- prefix: build the Wine prefix (.NET, VC++, no sound), then drop the download caches ----------
FROM wine AS prefix
ARG WINETRICKS_TAG=20260125
ARG WINETRICKS_SHA256=431f82fc74000e6c864409f1d8fb495d696c03928808e3e8acffc45179312a7b
ENV WINEPREFIX=/wine WINEARCH=win64 WINEDEBUG=-all
# Do NOT put mscoree in WINEDLLOVERRIDES: the env var beats the native override winetricks writes and stops the CLR from loading.
ENV WINEDLLOVERRIDES="winemenubuilder.exe=d"
RUN curl -fsSL https://raw.githubusercontent.com/Winetricks/winetricks/${WINETRICKS_TAG}/src/winetricks -o /usr/local/bin/winetricks \
 && echo "${WINETRICKS_SHA256}  /usr/local/bin/winetricks" | sha256sum -c - \
 && chmod +x /usr/local/bin/winetricks
# Prefix creation: disable the Mono/Gecko auto-download (it waits ~300 s and then fails in a headless container).
# This override is for this one step only; it must NOT stay set afterwards or the real .NET CLR can't load.
RUN WINEDLLOVERRIDES="mscoree=;mshtml=;winemenubuilder.exe=d" xvfb-run -a wineboot --init && wineserver -w
RUN xvfb-run -a winetricks -q dotnet48 && wineserver -w
RUN xvfb-run -a winetricks -q vcrun2019 sound=disabled && wineserver -w
# .NET queues native compilation of its libraries, and its service works through that queue a few minutes after every container
# start, using about one core for several minutes. Do the 64-bit queue here once (Torch is 64-bit), then disable the services.
# ngen exits non-zero because a few optional legacy libraries (ADODB, stdole) do not exist; that is harmless.
RUN xvfb-run -a bash -ec 'wine "C:\\windows\\Microsoft.NET\\Framework64\\v4.0.30319\\ngen.exe" executeQueuedItems /nologo /silent || echo "ngen exit code $?"; \
    for s in 32 64; do wine reg add "HKLM\\SYSTEM\\CurrentControlSet\\Services\\clr_optimization_v4.0.30319_$s" /v Start /t REG_DWORD /d 4 /f; done' \
 && wineserver -w
RUN rm -rf /root/.cache /wine/drive_c/windows/Temp/* /wine/drive_c/windows/Installer /wine/drive_c/ProgramData/Package\ Cache

# ---------- ntsync: rebuild wineserver and ntdll.so with ntsync ----------
# ntsync (Linux 6.14+) lets the kernel do Windows thread synchronisation instead of round trips to wineserver.
# Wine 11.0 has the code, but WineHQ builds the trixie package against 6.12 headers, which leaves it out. So build only these
# files from the same Wine release with newer kernel headers. All three must match: a wineserver using ntsync cannot serve an
# ntdll without it. Without /dev/ntsync in the container Wine falls back to the normal wineserver path.
FROM ${BASE} AS ntsync
ARG DEBIAN_FRONTEND=noninteractive
ARG WINE_SOURCE=11.0
ARG WINE_SOURCE_SHA256=c07a6857933c1fc60dff5448d79f39c92481c1e9db5aa628db9d0358446e0701
RUN echo 'deb http://deb.debian.org/debian trixie-backports main' > /etc/apt/sources.list.d/backports.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl xz-utils make flex bison gcc gcc-multilib libc6-dev-i386 \
 && apt-get install -y --no-install-recommends -t trixie-backports linux-libc-dev \
 && test -f /usr/include/linux/ntsync.h
RUN curl -fsSL -o /tmp/wine.tar.xz https://dl.winehq.org/wine/source/11.0/wine-${WINE_SOURCE}.tar.xz \
 && echo "${WINE_SOURCE_SHA256}  /tmp/wine.tar.xz" | sha256sum -c - \
 && mkdir -p /src /b64 /b32 /out/bin /out/lib/wine/x86_64-unix /out/lib/wine/i386-unix \
 && tar -xJf /tmp/wine.tar.xz -C /src --strip-components=1
RUN cd /b64 && /src/configure --prefix=/opt/wine-stable --enable-win64 --without-mingw --without-x --without-freetype \
 && make -j"$(nproc)" server/wineserver dlls/ntdll/ntdll.so
RUN cd /b32 && CC="gcc -m32" /src/configure --prefix=/opt/wine-stable --host=i686-linux-gnu --without-mingw --without-x --without-freetype \
 && make -j"$(nproc)" dlls/ntdll/ntdll.so
RUN cp /b64/server/wineserver /out/bin/ \
 && cp /b64/dlls/ntdll/ntdll.so /out/lib/wine/x86_64-unix/ \
 && cp /b32/dlls/ntdll/ntdll.so /out/lib/wine/i386-unix/ \
 && strip --strip-unneeded /out/bin/wineserver /out/lib/wine/*/ntdll.so \
 && grep -q /dev/ntsync /out/bin/wineserver

# ---------- gui: the Go supervisor ----------
FROM golang:1-bookworm AS gui
WORKDIR /src
COPY gui/go.mod gui/*.go gui/ui.html ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/sedsgui .

# ---------- final ----------
FROM wine
ARG DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends lib32gcc-s1 lib32stdc++6 libc6-i386 \
 && rm -rf /var/lib/apt/lists/* \
 && mkdir -p /opt/steamcmd \
 && curl -fsSL https://steamcdn-a.akamaihd.net/client/installer/steamcmd_linux.tar.gz | tar -xz -C /opt/steamcmd
COPY --from=prefix /wine /wine
COPY --from=ntsync /out/ /opt/wine-stable/
COPY --from=gui /out/sedsgui /usr/local/bin/sedsgui
COPY image/run-torch.sh image/install-ds.sh image/bootstrap.sh /usr/local/bin/
RUN chmod +x /usr/local/bin/run-torch.sh /usr/local/bin/bootstrap.sh /usr/local/bin/install-ds.sh /usr/local/bin/sedsgui
ENV WINEPREFIX=/wine WINEARCH=win64 WINEDEBUG=-all WINEDLLOVERRIDES="winemenubuilder.exe=d" \
    DS_DIR=/ds INSTANCE_DIR=/instance \
    TORCH_CMD=/usr/local/bin/run-torch.sh LISTEN=:8080 REMOTE_URL=http://127.0.0.1:8081 AUTOSTART=true
EXPOSE 8080/tcp 27016/udp 8766/udp
CMD ["sedsgui"]
