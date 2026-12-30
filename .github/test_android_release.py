import unittest

from unittest.mock import patch

from android_release import check_release, validate


class ReleaseTest(unittest.TestCase):
    def check(self, code=8, target=None, extra=()):
        releases = [{"tag_name": "android-v0.7", "draft": False}, *extra]
        return check_release("0.8", code, "head", releases, target)

    def test_new_and_retry(self):
        self.assertFalse(self.check())
        self.assertFalse(self.check(target="head"))
        draft = {"tag_name": "android-v0.8", "draft": True, "target_commitish": "head"}
        self.assertTrue(self.check(extra=[draft]))
        with self.assertRaises(ValueError):
            self.check(extra=[dict(draft, target_commitish="other")])

    def test_reject_wrong_commit_or_published_tag(self):
        with self.assertRaises(ValueError):
            self.check(target="other")
        with self.assertRaises(ValueError):
            self.check(extra=[{"tag_name": "android-v0.8", "draft": False}])

    def test_version_code_must_increase(self):
        for code in (6, 7):
            with self.assertRaises(ValueError):
                self.check(code)

    def test_retry_checks_newer_release_on_second_page(self):
        apk = {"versionName": "0.8", "versionCode": 8}
        newer = '[[], [{"tag_name":"android-v0.9","draft":false,"body":"Android versionCode: 9"}]]'
        with patch("android_release.subprocess.check_output", side_effect=["", "[[]]", "", newer]):
            self.assertFalse(validate(apk, "owner/repo", "head"))
            with self.assertRaisesRegex(ValueError, "android-v0.9"):
                validate(apk, "owner/repo", "head")

    def test_unknown_published_version_fails_closed(self):
        with self.assertRaisesRegex(ValueError, "Missing"):
            self.check(extra=[{"tag_name": "android-v0.9", "draft": False}])
