#!/bin/bash
set -ex

function make_output() {
    local process_name=`pwd | awk -F '/' '{ print $NF; }'`
    (
        CGO_ENABLED=0 GOOS=linux GOARCH=amd64 ${GOROOT}/bin/go build -o ${process_name} ./cmd/server &&
        upx --lzma ${process_name} &&
        rm -rf output &&
        mkdir -p output &&
        mkdir -p output/bin &&
        echo "${process_name}" >> output/bin/process-name.ini &&
        mkdir -p output/data &&
        mkdir -p output/lib &&
        mkdir -p output/log &&
        mkdir -p output/testDoc &&
        mkdir -p output/unittest &&
        mkdir -p output/views &&
        cp ${process_name} output/bin/
    ) ||  { echo "[make output error]"; exit 1; }
}
make_output
echo "[build done!]"
exit 0

