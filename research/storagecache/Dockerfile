FROM golang:1.27.4-bookworm

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates git gcc g++ python3 \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src
COPY . .

RUN go mod download \
    && go test -c -tags goplsd_storage_research -o /usr/local/bin/storage-corpus ./internal/semanticindex

WORKDIR /src/research/storagecache
RUN go mod download \
    && go build -trimpath -o /usr/local/bin/storagebench .

ENTRYPOINT ["python3", "/src/research/storagecache/study.py"]
