# compares a dblab 4.2 api recording (old) with a later recording of the same instance (new).
#
# usage:
#   jq -n -r --slurpfile old OLD.json --slurpfile new NEW.json \
#     --argjson volatile VOLATILE --argjson allowed ALLOWED -f _compare_42.jq
#
# prints one line per difference and nothing when the recordings match:
#   missing <path>                     the path exists in old and not in new
#   type <path> <old> -> <new>         the path exists in both with a different json type, named on
#                                      the line; nothing below it is compared
#   value <path> <old> -> <new>        a scalar differs and the path is not volatile; both values are
#                                      printed as compact json
#   unexpected <path>                  the path exists in new and not in old, and is not allowed
# <path> is a jq path array in compact json, e.g. ["clones",0,"id"].
#
# volatile and allowed are arrays of entries {"path": [...], "reason": "..."}; every entry needs a
# non-empty reason. an entry matches a path of the same length element by element; the string "*"
# matches any array index and nothing else, so object keys are always named. a volatile path is still
# checked for missing and type, only its value is ignored. an allowed path is a key or array index
# that new may add.
#
# both recordings are normalized first, so arrays whose order the api does not define compare
# positionally: every array of strings is sorted, arrays of objects under a "clones" or "snapshots"
# key are sorted by id, and under a "branches" or "pools" key by name. every other array, including
# a top-level one, keeps its order, so a list endpoint is compared under its key, e.g.
# {"clones": <GET /clones>}.

def check_document($name):
  if length != 1 then error("\($name) must hold exactly one json document, got \(length)") else .[0] end;

def check_entries($name):
  if type != "array" then error("\($name) must be an array of entries") else . end
  | .[]
  | select(type != "object" or (.path | type) != "array" or (.reason | type) != "string" or .reason == "")
  | error("\($name) entry needs a path array and a reason: \(tojson)");

def path_matches($pattern; $path):
  ($pattern | length) == ($path | length)
  and all(range(0; $path | length);
    . as $i | $pattern[$i] == $path[$i] or ($pattern[$i] == "*" and ($path[$i] | type) == "number"));

def listed($entries; $path): any($entries[]; path_matches(.path; $path));

def sort_unordered($key):
  if all(.[]; type == "string") then sort
  elif ($key == "clones" or $key == "snapshots") and all(.[]; type == "object") then sort_by(.id)
  elif ($key == "branches" or $key == "pools") and all(.[]; type == "object") then sort_by(.name)
  else . end;

def normalize($key):
  if type == "object" then with_entries(.key as $k | .value |= normalize($k))
  elif type == "array" then map(normalize(null)) | sort_unordered($key)
  else . end;

def compare($o; $n; $path):
  if ($o | type) != ($n | type) then "type \($path | tojson) \($o | type) -> \($n | type)"
  elif ($o | type) == "object" then
    ( ($o | keys[]) as $k
      | if ($n | has($k)) then compare($o[$k]; $n[$k]; $path + [$k]) else "missing \($path + [$k] | tojson)" end ),
    ( ($n | keys[]) as $k
      | select(($o | has($k)) | not)
      | ($path + [$k]) as $p
      | select(listed($allowed; $p) | not)
      | "unexpected \($p | tojson)" )
  elif ($o | type) == "array" then
    ( range(0; $o | length) as $i
      | if $i < ($n | length) then compare($o[$i]; $n[$i]; $path + [$i]) else "missing \($path + [$i] | tojson)" end ),
    ( range($o | length; $n | length) as $i
      | ($path + [$i]) as $p
      | select(listed($allowed; $p) | not)
      | "unexpected \($p | tojson)" )
  elif $o != $n and (listed($volatile; $path) | not) then "value \($path | tojson) \($o | tojson) -> \($n | tojson)"
  else empty end;

($volatile | check_entries("volatile")),
($allowed | check_entries("allowed")),
compare($old | check_document("old") | normalize(null); $new | check_document("new") | normalize(null); [])
