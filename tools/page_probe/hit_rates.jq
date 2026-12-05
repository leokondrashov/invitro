# Usage: jq -nr -f hit_rates.jq path/to/data/*/samples.json
# Also accepts samples.jsonl. Rates are fractions in [0, 1].
# Unknown residency and absent conditions produce blank cells, not misses.
reduce (
  inputs
  | input_filename as $path
  | (if type == "array" then .[] else . end)
  | {
      page: ($path | split("/") | .[-2]),
      condition: .condition,
      cached: .cached_before_probe
    }
) as $sample ({};
  if ($sample.condition | type) != "string" then
    error("sample is missing a string condition")
  else
    .[$sample.page][$sample.condition] |= (
      (. // {hits: 0, misses: 0})
      | if $sample.cached == true then .hits += 1
        elif $sample.cached == false then .misses += 1
        else . end
    )
  end
)
| . as $pages
| (["cold"] + ([$pages[] | keys[] | select(. != "cold")] | unique)) as $conditions
| (["page"] + $conditions | @csv),
  ($pages | to_entries | sort_by(.key)[]
   | . as $page
   | ([$page.key] + [
       $conditions[]
       | $page.value[.] as $counts
       | (($counts.hits // 0) + ($counts.misses // 0)) as $n
       | if $n > 0 then $counts.hits / $n else null end
     ]) | @csv)
