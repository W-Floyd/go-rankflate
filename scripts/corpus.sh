#!/bin/zsh
# Builds the spike corpus in $1: plain payloads, then each compressed by every
# installed tool. Text payloads come from GOROOT and the sibling repos.
set -eu
out=${1:?usage: corpus.sh DIR}
n=${N:-8388608}
mkdir -p $out/plain $out/comp
root=$(go env GOROOT)
git=${0:A:h:h:h}
cat_first() { head -c $n }
find $root/src -name '*.go' -type f | sort | xargs cat | cat_first > $out/plain/go
find $git -name '*.md' -type f -size -512k -not -path '*/node_modules/*' -not -path '*/.git/*' 2>/dev/null | sort | xargs cat | cat_first > $out/plain/md
find $git $root -name '*.json' -type f -size -2M -not -path '*/node_modules/*' -not -path '*/.git/*' 2>/dev/null | sort | xargs cat | cat_first > $out/plain/json

# Stored-heavy: a tar of zstd-compressed tars, with some text members between.
tmp=$(mktemp -d)
i=0
for d in $root/src/*/; do
  i=$((i+1))
  tar -cf - -C $d . 2>/dev/null | zstd -q -10 -c > $tmp/$i.tar.zst
  [[ $((i % 4)) == 0 ]] && find $d -name '*.go' -type f | head -20 | xargs cat > $tmp/$i.txt
done
tar -cf - -C $tmp . | head -c $((n * 4)) > $out/plain/storedheavy
rm -rf $tmp

for p in go md json; do
  f=$out/plain/$p
  for l in 1 6 9; do gzip -$l -c < $f > $out/comp/$p.gzip$l.gz; done
  for l in 1 6 9; do python3 -I -c 'import ctypes,sys
z=ctypes.CDLL(sys.argv[1]);d=sys.stdin.buffer.read();n=ctypes.c_ulong(len(d)+len(d)//100+1024);o=ctypes.create_string_buffer(n.value)
assert z.compress2(o,ctypes.byref(n),d,ctypes.c_ulong(len(d)),int(sys.argv[2]))==0
sys.stdout.buffer.write(o.raw[:n.value])' /opt/homebrew/opt/zlib-ng-compat/lib/libz.dylib $l < $f > $out/comp/$p.zlibng$l.zz; done
  for l in 1 6 9 10 11 12; do libdeflate-gzip -$l -c < $f > $out/comp/$p.libdeflate$l.gz; done
  pigz -6 -c < $f > $out/comp/$p.pigz6.gz
  for l in 1 5 7 9; do 7zz a -tgzip -mx=$l -si -so x.gz < $f > $out/comp/$p.7zip$l.gz 2>/dev/null; done
  command -v zopfli >/dev/null && zopfli -c $f > $out/comp/$p.zopfli.gz || true
done
gzip -6 -c < $out/plain/storedheavy > $out/comp/storedheavy.gzip6.gz
ls -l $out/plain $out/comp
