#!/bin/sh
set -eu

max_cache_age_seconds=$((14 * 24 * 60 * 60))
cache_file="${LOCALIRS_SLOW_EOL_CACHE:?LOCALIRS_SLOW_EOL_CACHE is required}"
products_file="${LOCALIRS_SLOW_EOL_PRODUCTS:?LOCALIRS_SLOW_EOL_PRODUCTS is required}"

validate_product_entries() {
    /usr/bin/python3 - "$1" "$2" <<'PY'
import json
import sys

payload_path, products_path = sys.argv[1:3]

with open(products_path, encoding="utf-8") as handle:
    mapping = json.load(handle)

with open(payload_path, encoding="utf-8") as handle:
    payload = json.load(handle)

products = mapping.get("products")
if not isinstance(products, list) or not products:
    raise SystemExit("products mapping must contain a non-empty products list")

if not isinstance(payload, list):
    raise SystemExit("product payload must be a list")

for entry in payload:
    if not isinstance(entry, dict):
        raise SystemExit("product payload entries must be objects")
    cycle = entry.get("cycle")
    if not isinstance(cycle, str) or not cycle:
        raise SystemExit("product payload entries must include a non-empty cycle")
    if "eol" in entry:
        eol = entry["eol"]
        if eol is not None and not isinstance(eol, (bool, str)):
            raise SystemExit("product payload eol must be a string, boolean, or null")
PY
}

configured_products() {
    /usr/bin/python3 - "$products_file" <<'PY'
import json
import re
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    mapping = json.load(handle)

products = mapping.get("products")
if not isinstance(products, list) or not products:
    raise SystemExit("products mapping must contain a non-empty products list")

seen = set()
slug_pattern = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*$")
for entry in products:
    if not isinstance(entry, dict):
        raise SystemExit("products entries must be objects")
    product = entry.get("product")
    if not isinstance(product, str) or not slug_pattern.fullmatch(product):
        raise SystemExit("products entries must include a safe API product slug")
    if product in seen:
        raise SystemExit("products entries must be unique")
    os_ids = entry.get("os_ids")
    if not isinstance(os_ids, list) or not os_ids or not all(isinstance(item, str) and item for item in os_ids):
        raise SystemExit("products entries must include non-empty os_ids")
    seen.add(product)
    print(product)
PY
}

cache_is_fresh() {
    cache_path="$1"

    [ -s "$cache_path" ] || return 1

    modified_at="$(stat -c '%Y' "$cache_path" 2>/dev/null)" || return 1
    now="$(date +%s)"
    age_seconds=$((now - modified_at))

    [ "$age_seconds" -ge 0 ] || return 1
    [ "$age_seconds" -le "$max_cache_age_seconds" ]
}

cache_is_valid() {
    cache_path="$1"

    [ -s "$cache_path" ] || return 1

    /usr/bin/python3 - "$cache_path" "$products_file" <<'PY'
import json
import re
import sys

cache_path, products_path = sys.argv[1:3]

with open(products_path, encoding="utf-8") as handle:
    mapping = json.load(handle)

products = mapping.get("products")
if not isinstance(products, list) or not products:
    raise SystemExit("products mapping must contain a non-empty products list")

expected = []
slug_pattern = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*$")
for entry in products:
    if not isinstance(entry, dict):
        raise SystemExit("products entries must be objects")
    product = entry.get("product")
    if not isinstance(product, str) or not slug_pattern.fullmatch(product):
        raise SystemExit("products entries must include a safe API product slug")
    expected.append(product)

with open(cache_path, encoding="utf-8") as handle:
    cache = json.load(handle)

if not isinstance(cache, dict):
    raise SystemExit("cache payload must be an object")

for product in expected:
    if product not in cache:
        raise SystemExit(f"cache missing {product}")
    entries = cache[product]
    if not isinstance(entries, list):
        raise SystemExit(f"cache product {product} must be a list")
    for item in entries:
        if not isinstance(item, dict):
            raise SystemExit(f"cache product {product} entries must be objects")
        cycle = item.get("cycle")
        if not isinstance(cycle, str) or not cycle:
            raise SystemExit(f"cache product {product} entries must include cycle")
        if "eol" in item:
            eol = item["eol"]
            if eol is not None and not isinstance(eol, (bool, str)):
                raise SystemExit(f"cache product {product} eol must be a string, boolean, or null")
PY
}

cache_is_usable() {
    cache_is_fresh "$1" && cache_is_valid "$1" 2>/dev/null
}

refresh_cache() {
    cache_dir="$(dirname -- "$cache_file")"
    products="$(configured_products)" || return 1

    mkdir -p "$cache_dir"
    temp_dir="$(mktemp -d "$cache_dir/.localirs-eol.XXXXXX")"
    manifest_file="$temp_dir/manifest"
    : >"$manifest_file"
    cleanup() {
        rm -rf "$temp_dir"
    }
    trap cleanup EXIT HUP INT TERM

    for product in $products; do
        response_file="$(mktemp "$temp_dir/response.XXXXXX")" || return 1
        if ! curl --fail --max-time 30 --silent --show-error --location \
            "https://endoflife.date/api/$product.json" >"$response_file"; then
            return 1
        fi
        if ! validate_product_entries "$response_file" "$products_file" 2>/dev/null; then
            return 1
        fi
        printf '%s\t%s\n' "$product" "$response_file" >>"$manifest_file"
    done

    aggregate_file="$temp_dir/eol-cache.json"
    if ! /usr/bin/python3 - "$aggregate_file" "$manifest_file" <<'PY' 2>/dev/null
import json
import sys

output_path = sys.argv[1]
manifest_path = sys.argv[2]

payload = {}
with open(manifest_path, encoding="utf-8") as manifest:
    entries = [line.rstrip("\n").split("\t", 1) for line in manifest]

for product, response_path in entries:
    with open(response_path, encoding="utf-8") as handle:
        payload[product] = json.load(handle)

with open(output_path, "w", encoding="utf-8") as handle:
    json.dump(payload, handle, sort_keys=True, separators=(",", ":"))
PY
    then
        return 1
    fi

    mv "$aggregate_file" "$cache_file" || return 1
    trap - EXIT HUP INT TERM
    cleanup
}

if refresh_cache; then
    exit 0
fi

if cache_is_usable "$cache_file"; then
    exit 0
fi

echo "valid cached EOL data is unavailable" >&2
exit 1
