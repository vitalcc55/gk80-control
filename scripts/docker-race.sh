#!/bin/sh
set -eu
export GOENV=off GOWORK=off GOTOOLCHAIN=local
mkdir -p /work
cp -a /source/. /work/
cd /work
echo 'Preparing pinned Node.js and Go dependencies (network required)'
curl --fail --silent --show-error --location --retry 2 -o /tmp/node.tar.gz https://nodejs.org/dist/v24.22.2/node-v24.22.2-linux-x64.tar.gz
echo '361718c444e49af2ca5a110c83ba6a8901143f23ab285ebbef0341f391f482a9  /tmp/node.tar.gz' | sha256sum -c -
mkdir /tmp/node
tar -xzf /tmp/node.tar.gz --strip-components=1 -C /tmp/node
export PATH="/tmp/node/bin:$PATH"
go version
node --version
npm --version
gcc --version | head -n 1
go mod download
go mod tidy -diff
echo 'Running Linux race profile with prepared Go modules'
npm run check:race
