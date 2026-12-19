# forge-waf is cross-compiled on the build host (make image-binaries), one
# binary per architecture; buildx sets TARGETARCH for each platform. With no
# RUN steps a multi-arch build never executes target code, so it needs no
# QEMU. The Core Rule Set is compiled into the binary.
FROM gcr.io/distroless/static:nonroot
ARG TARGETARCH
WORKDIR /
COPY forge-waf-linux-${TARGETARCH} /forge-waf
USER 65532:65532

ENTRYPOINT ["/forge-waf"]
