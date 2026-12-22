# check=skip=InvalidDefaultArgInFrom
# What cmd/image usb runs in: wolfi-base (build/versions.env, handed in by task tools) and the
# packages build/tools/apko.yaml names, each at its pin in build/tools/apko.lock.yaml, which task
# tools hands in as /keys/pins (image lock pins tools). Why each package is there, the
# configuration says.
ARG WOLFI_BASE_IMAGE

FROM ${WOLFI_BASE_IMAGE}
RUN --mount=type=bind,from=packages,target=/packages \
    --mount=type=bind,from=keys,target=/keys \
    cp /keys/melange.rsa.pub /etc/apk/keys/ && \
    apk add --no-cache --repository /packages $(cat /keys/pins) && \
    rm /etc/apk/keys/melange.rsa.pub && \
    test -z "$(python3.13 -c 'import hashlib' 2>&1)" && \
    /usr/lib/systemd/systemd-measure --version >/dev/null && \
    gresource help >/dev/null
ENTRYPOINT ["/bin/bash"]
