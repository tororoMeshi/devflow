FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN go build -o /bin/devflow ./cmd/devflow && \
    go build -o /bin/devflow-runner ./cmd/devflow-runner && \
    go build -o /bin/codex-adapter ./cmd/devflow-codex-adapter

FROM build AS tests
RUN groupadd --gid 1001 test && useradd --uid 1001 --gid 1001 --create-home test
USER test
ENV GOCACHE=/tmp/go-cache GOPATH=/tmp/go GOMODCACHE=/go/pkg/mod GOPROXY=off

FROM golang:1.26 AS worker
LABEL devflow.phase4a.worker=source-edit
RUN groupadd --gid 1001 test && useradd --uid 1001 --gid 1001 --create-home test && \
    command -v python3
COPY --from=build /bin/devflow /bin/devflow-runner /bin/codex-adapter /usr/local/bin/
COPY runtime/work/phase3/check_adapter.py runtime/work/phase3/contract-inputs.cue runtime/work/phase3/task-request.md /opt/phase3/
COPY runtime/work/phase2/check_adapter.py runtime/work/phase2/contract-codex.cue runtime/work/phase2/task-request.md /opt/phase2/
COPY runtime/work/phase3b/fault.py /opt/phase3b/
COPY runtime/work/phase4a/check_adapter.py runtime/work/phase4a/source-edit-lab.cue /opt/phase4a/
COPY runtime/work/phase4a/fixture/target.txt /opt/phase4a/fixture/target.txt
RUN chmod 755 /opt/phase3b/fault.py && \
    chmod 644 /opt/phase2/check_adapter.py /opt/phase3/check_adapter.py
USER test
WORKDIR /project
