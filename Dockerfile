# Build environment
# -----------------
FROM mirror.gcr.io/library/golang:1.26-trixie@sha256:d4ca7b1da911392371dfaa6475e733b7a6426da36ab8d28ccc7b0899c8191cf9 AS builder
LABEL stage=builder

WORKDIR /src

COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download

COPY main.go main.go
COPY ddl/ ddl/
COPY internal/ internal/

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /bin/showback .

# Runtime environment
# -------------------
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /bin/showback /showback

# Numeric, not nonroot:nonroot. The chart sets runAsNonRoot, and the kubelet can verify that
# only for a numeric user: with a name every pod fails CreateContainerConfigError "image has
# non-numeric user (nonroot), cannot verify user is non-root" (0.1.2 on kind). 65532 is
# distroless's nonroot.
USER 65532:65532
EXPOSE 8080

ENTRYPOINT ["/showback"]
