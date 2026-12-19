# The binary is built by CI (see .github/workflows/image.yml) and copied in.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY bin/buzzsaw-linux-amd64 /buzzsaw
EXPOSE 8088
ENTRYPOINT ["/buzzsaw"]
CMD ["serve", "--addr", "0.0.0.0:8088", "--cache-dir", "/cache"]
