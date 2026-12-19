# Build environment
# -----------------
FROM mirror.gcr.io/library/golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS builder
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
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=builder /bin/showback /showback

# Numeric, not nonroot:nonroot. The chart sets runAsNonRoot, and the kubelet can verify that
# only for a numeric user: with a name every pod fails CreateContainerConfigError "image has
# non-numeric user (nonroot), cannot verify user is non-root" (0.1.2 on kind). 65532 is
# distroless's nonroot.
USER 65532:65532
EXPOSE 8080

ENTRYPOINT ["/showback"]
