# The forge-operator OLM catalog: opm serving catalog/ (make catalog).
# There's no RUN step to pre-build opm's cache, so the image builds for
# every architecture without QEMU; opm builds the cache when it starts.
# Keep OPM_VERSION in step with the Makefile's.
ARG OPM_VERSION=v1.74.0
FROM quay.io/operator-framework/opm:${OPM_VERSION}
ENTRYPOINT ["/bin/opm"]
CMD ["serve", "/configs", "--cache-dir=/tmp/cache"]
COPY catalog /configs
LABEL operators.operatorframework.io.index.configs.v1=/configs
