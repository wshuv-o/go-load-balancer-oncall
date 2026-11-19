#!/usr/bin/env bash
# gen-certs.sh DIR [DAYS]
# Creates a self-signed CA in DIR (once) and issues DIR/leaf.pem + leaf-key.pem
# for app.edge.test and *.edge.test, valid for DAYS days (default 90).
# Re-running replaces only the leaf, atomically, so a reload picks it up.
set -euo pipefail
dir=${1:?usage: gen-certs.sh DIR [DAYS]}
days=${2:-90}
mkdir -p "$dir"
cd "$dir"
if [[ ! -f ca.pem ]]; then
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
    -keyout ca-key.pem -out ca.pem -days 3650 -subj "/CN=edge-lb game day CA" 2>/dev/null
  chmod 600 ca-key.pem
fi
tmp=$(mktemp -d "$PWD/.leaf.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout "$tmp/leaf-key.pem" -out "$tmp/leaf.csr" -subj "/CN=app.edge.test" 2>/dev/null
printf 'subjectAltName=DNS:app.edge.test,DNS:*.edge.test\nextendedKeyUsage=serverAuth\nkeyUsage=digitalSignature\n' > "$tmp/ext.cnf"
openssl x509 -req -in "$tmp/leaf.csr" -CA ca.pem -CAkey ca-key.pem -CAcreateserial \
  -days "$days" -out "$tmp/leaf.pem" -extfile "$tmp/ext.cnf" 2>/dev/null
chmod 600 "$tmp/leaf-key.pem"
mv -f "$tmp/leaf-key.pem" leaf-key.pem
mv -f "$tmp/leaf.pem" leaf.pem
echo "issued $dir/leaf.pem for app.edge.test, *.edge.test: $(openssl x509 -in leaf.pem -noout -enddate)"
