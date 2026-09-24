#!/bin/sh
# Render drawbar's gir deployment from the Helm chart into one manifest file.
#
#   deploy/gir/render.sh [OUTDIR]          (default: deploy/gir/out)
#
# Environment:
#   DRAWBAR_IMAGE_TAG       image tag to deploy (default: the chart's appVersion)
#   DRAWBAR_BUILD_METADATA  buildctl --metadata-file output of the push; the
#                           pushed digest is read from it and pinned
#   DRAWBAR_IMAGE_DIGEST    sha256:... to pin directly (overrides the above)
set -eu

here=$(cd "$(dirname "$0")" && pwd)
out=${1:-$here/out}
tag=${DRAWBAR_IMAGE_TAG:-}
digest=${DRAWBAR_IMAGE_DIGEST:-}

if [ -z "$digest" ] && [ -n "${DRAWBAR_BUILD_METADATA:-}" ]; then
  digest=$(tr -d ' \n' < "$DRAWBAR_BUILD_METADATA" |
    sed -n 's/.*"containerimage.digest":"\(sha256:[0-9a-f]\{64\}\)".*/\1/p')
  if [ -z "$digest" ]; then
    echo "render.sh: no containerimage.digest in $DRAWBAR_BUILD_METADATA" >&2
    exit 1
  fi
fi

set -- template drawbar "$here/../helm/drawbar" \
  --namespace gitea \
  --values "$here/values.yaml"
[ -n "$tag" ] && set -- "$@" --set-string "image.tag=$tag"
[ -n "$digest" ] && set -- "$@" --set-string "image.digest=$digest"

mkdir -p "$out"
helm "$@" > "$out/drawbar.yaml"
echo "rendered $out/drawbar.yaml: $(grep -m1 'image: ' "$out/drawbar.yaml" | sed 's/^ *//')"
