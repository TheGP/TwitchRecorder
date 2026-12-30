"""Validate the same APK metadata before signing and immediately before publication."""
import json
import os
import re
import subprocess
import sys
from pathlib import Path


def published_code(release):
    if release["tag_name"] == "android-v0.7":
        return 7  # First release predates version metadata.
    codes = re.findall(r"^Android versionCode: ([0-9]+)$", (release.get("body") or "").replace("\r", ""), re.M)
    if len(codes) != 1:
        raise ValueError(f"Missing or ambiguous versionCode for {release['tag_name']}")
    return int(codes[0])


def check_release(version, code, commit, releases, target):
    if not re.fullmatch(r"[0-9]+(?:\.[0-9]+)+", version) or type(code) is not int or code < 1:
        raise ValueError("Invalid Android version")
    tag = f"android-v{version}"
    if target and target != commit:
        raise ValueError(f"{tag} points to another commit")
    draft = False
    for release in releases:
        name = release["tag_name"]
        if not name.startswith("android-v"):
            continue
        if release["draft"]:
            if name == tag:
                if not target and release["target_commitish"] != commit:
                    raise ValueError("Draft belongs to a different commit")
                draft = True
            continue
        if name == tag or code <= published_code(release):
            raise ValueError(f"Increment versionName and versionCode beyond {name}")
    return draft


def validate(apk, repo, commit):
    version, code = apk["versionName"], apk["versionCode"]
    tag = f"android-v{version}"
    ref = f"refs/tags/{tag}"
    refs = subprocess.check_output(["git", "ls-remote", f"https://github.com/{repo}.git",
                                    ref, ref + "^{}"], text=True)
    targets = {name: sha for sha, name in (line.split() for line in refs.splitlines())}
    pages = json.loads(subprocess.check_output(["gh", "api", "--paginate", "--slurp",
                                               f"repos/{repo}/releases?per_page=100"]))
    releases = (release for page in pages for release in page)
    return check_release(version, code, commit, releases, targets.get(ref + "^{}", targets.get(ref)))


if __name__ == "__main__":
    apk = json.loads(Path(sys.argv[1]).read_text())["elements"][0]
    tag = "android-v" + apk["versionName"]
    if os.environ["GITHUB_REF_TYPE"] == "tag" and tag != os.environ["GITHUB_REF_NAME"]:
        raise ValueError("Tag does not match APK version")
    if os.environ["PUBLISH"] == "true":
        draft = validate(apk, os.environ["GITHUB_REPOSITORY"], os.environ["GITHUB_SHA"])
        print(f"draft={str(draft).lower()}")
        print(f"tag={tag}")
        print(f"code={apk['versionCode']}")
