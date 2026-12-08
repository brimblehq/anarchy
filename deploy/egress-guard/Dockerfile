# Build context is the output of scripts/prepare-egress-guard.ps1.
# scratch requires no base image download. The binary and CA bundle are inputs.
FROM scratch
COPY brimble /usr/local/bin/brimble
COPY ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/brimble"]
