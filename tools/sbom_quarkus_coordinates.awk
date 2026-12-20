# Correct the Maven coordinates syft guesses for Quarkus fast-jar libraries.
#
# Input: syft's pretty-printed cyclonedx-json output (SYFT_FORMAT_PRETTY=true:
# two-space indentation, one key per line). Output: the same document, byte
# for byte, except for the components below.
#
# A jar without META-INF/maven/**/pom.properties gives syft no groupId, so
# syft guesses one from the manifest or the package names (io.opentelemetry.api
# for opentelemetry-api). Quarkus names every jar in lib/main and lib/boot
# <groupId>.<artifactId>-<version>.jar, which carries the real groupId. For a
# component that syft's java-archive cataloger found at exactly one such path,
# outside any other archive, and with no pom.properties evidence (no
# syft:metadata:-:groupID property):
#
#   - when the file name is exactly <group>.<name>-<version>.jar, with syft's
#     own name and version, <name>-<version> has exactly one "-<digit>"
#     boundary (so the artifactId/version split is the only one possible),
#     the name holds no dot, and the purl is pkg:maven/<x>/<name>@<version>
#     with no qualifier: group and purl become <group>, and the property
#     ai-sdlc:maven:coordinates=quarkus-fast-jar-filename records why;
#   - otherwise the component is left as syft wrote it, with the property
#     ai-sdlc:maven:coordinates=syft-inferred (the groupId is syft's guess).
#
# Components with pom.properties evidence and everything else pass through
# unchanged. bom-ref, cpe and dependencies are not rewritten: bom-ref is an
# opaque identifier, and the cpe is syft's own guess either way.
#
# POSIX awk only (it runs under busybox awk in the Tekton sbom step).
# The Tekton task runtime/k8s/deploy/tekton-ci/ci/task-oci-image-append.yaml
# embeds a byte-identical copy of this program; a test keeps them equal.

function value(line) {
  sub(/^ *"[^"]*": "/, "", line)
  sub(/",?$/, "", line)
  return line
}

function comma(line) {
  return line ~ /,$/ ? "," : ""
}

function emit(   i, name, version, purl, path, virtual, pom, cataloger, more, nameline, purlline, groupline, inprops, propend, key, base, suffix, group, bounds, rest, ok, verdict) {
  name = version = purl = path = virtual = cataloger = key = ""
  pom = more = nameline = purlline = groupline = inprops = propend = 0
  for (i = 1; i <= n; i++) {
    if (inprops) {
      if (buf[i] ~ /^      \],?$/) { propend = i; inprops = 0 }
      else if (buf[i] ~ /^          "name": "/) key = value(buf[i])
      else if (buf[i] ~ /^          "value": "/) {
        if (key == "syft:package:foundBy") cataloger = value(buf[i])
        else if (key == "syft:location:0:path") path = value(buf[i])
        else if (key == "syft:location:1:path") more = 1
        else if (key == "syft:metadata:virtualPath") virtual = value(buf[i])
        else if (key == "syft:metadata:-:groupID") pom = 1
        key = ""
      }
    }
    else if (buf[i] ~ /^      "name": "/) { name = value(buf[i]); nameline = i }
    else if (buf[i] ~ /^      "version": "/) version = value(buf[i])
    else if (buf[i] ~ /^      "purl": "/) { purl = value(buf[i]); purlline = i }
    else if (buf[i] ~ /^      "group": "/) groupline = i
    else if (buf[i] == "      \"properties\": [") inprops = 1
  }
  if (cataloger != "java-archive-cataloger" || pom || more || virtual != path || propend < 2 || buf[propend - 1] != "        }" \
      || path !~ /^\/deployments\/lib\/(main|boot)\/[A-Za-z0-9._-]+\.jar$/) {
    for (i = 1; i <= n; i++) print buf[i]
    return
  }
  base = path
  sub(/^.*\//, "", base)
  suffix = "." name "-" version ".jar"
  ok = nameline && purlline && name ~ /^[A-Za-z0-9_][A-Za-z0-9_-]*$/ && version ~ /^[0-9][A-Za-z0-9._-]*$/ \
    && length(base) > length(suffix) && substr(base, length(base) - length(suffix) + 1) == suffix
  if (ok) {
    group = substr(base, 1, length(base) - length(suffix))
    bounds = 0
    rest = name "-" version
    while (match(rest, /-[0-9]/)) { bounds++; rest = substr(rest, RSTART + 1) }
    rest = purl
    ok = group ~ /^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$/ && bounds == 1 \
      && sub(/^pkg:maven\/[A-Za-z0-9._-]+\//, "", rest) == 1 && rest == name "@" version
  }
  verdict = ok ? "quarkus-fast-jar-filename" : "syft-inferred"
  if (ok) {
    corrected++
    buf[purlline] = "      \"purl\": \"pkg:maven/" group "/" name "@" version "\"" comma(buf[purlline])
    if (groupline) buf[groupline] = "      \"group\": \"" group "\"" comma(buf[groupline])
  }
  else inferred++
  for (i = 1; i <= n; i++) {
    if (ok && !groupline && i == nameline) print "      \"group\": \"" group "\","
    if (i == propend - 1) {
      print buf[i] ","
      print "        {"
      print "          \"name\": \"ai-sdlc:maven:coordinates\","
      print "          \"value\": \"" verdict "\""
      print "        }"
    }
    else print buf[i]
  }
}

BEGIN { inside = 0; n = 0; corrected = 0; inferred = 0 }

!inside {
  print
  if ($0 == "  \"components\": [") inside = 1
  next
}

n == 0 && /^  \],?$/ { inside = 0; print; next }

{
  buf[++n] = $0
  if (n == 1 && $0 != "    {") { failed = "a component does not start where expected"; exit 1 }
  if ($0 ~ /^    \},?$/) { emit(); n = 0 }
}

END {
  if (failed == "" && (inside || n)) failed = "the document ended inside the component list"
  if (failed != "") { print "sbom coordinates: " failed > "/dev/stderr"; exit 1 }
  printf "Maven coordinates: %d from Quarkus fast-jar names, %d left as syft inferred them\n", corrected, inferred > "/dev/stderr"
}
