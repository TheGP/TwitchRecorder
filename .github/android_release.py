"""Check Android release metadata against the checked-out tags and GitHub releases."""
import json
import os
import re
import subprocess
import sys
from pathlib import Path


def check_release(version, code, commit, releases, tags, published_code):
    if not re.fullmatch(r"[0-9]+(?:\.[0-9]+)+", version) or type(code) is not int or code < 1:
        raise ValueError("Invalid Android version")
    tag = f"android-v{version}"
    if tag in tags and tags[tag] != commit:
        raise ValueError(f"{tag} points to another commit")
    for release in releases:
        name = release["tag_name"]
        if not name.startswith("android-v"):
            continue
        if release["draft"]:
            if name == tag and name not in tags and release["target_commitish"] != commit:
                raise ValueError("Draft belongs to a different commit")
            continue
        if name == tag or code <= published_code(name):
            raise ValueError(f"Increment versionName and versionCode beyond {name}")
    return tag


def git(*args):
    return subprocess.check_output(["git", *args], text=True).strip()


def published_code(tag):
    build = git("show", f"refs/tags/{tag}:android/app/build.gradle")
    match = re.search(r"^\s*versionCode\s+(\d+)\s*$", build, re.M)
    if not match:
        raise ValueError(f"Cannot determine versionCode for {tag}")
    return int(match[1])


if __name__ == "__main__":
    apk = json.loads(Path("app/build/outputs/apk/release/output-metadata.json").read_text())["elements"][0]
    tag = "android-v" + apk["versionName"]
    if os.environ["GITHUB_REF_TYPE"] == "tag" and tag != os.environ["GITHUB_REF_NAME"]:
        raise ValueError("Tag does not match APK version")
    releases = [r for page in json.load(sys.stdin) for r in page]
    if os.environ["PUBLISH"] == "true":
        tags = {name: git("rev-parse", f"refs/tags/{name}^{{commit}}")
                for name in git("tag", "--list", tag).splitlines()}
        check_release(apk["versionName"], apk["versionCode"], os.environ["GITHUB_SHA"],
                      releases, tags, published_code)
    print(f"tag={tag}")
