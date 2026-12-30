import unittest

from unittest.mock import patch

from android_release import check_release, draft_notes, published_code, validate


class ReleaseTest(unittest.TestCase):
    def check(self, code=8, target=None, extra=()):
        releases = [{"tag_name": "android-v0.7", "draft": False}, *extra]
        return check_release("0.8", code, "head", releases, target)

    def test_new_and_retry(self):
        self.assertFalse(self.check())
        self.assertFalse(self.check(target="head"))
        draft = {"tag_name": "android-v0.8", "draft": True, "target_commitish": "head"}
        self.assertEqual(draft, self.check(extra=[draft]))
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

    def test_reject_zero_and_duplicate_codes(self):
        for body in ("Android versionCode: 0", "Android versionCode: 7\r\nAndroid versionCode: 7"):
            with self.subTest(body=body), self.assertRaises(ValueError):
                self.check(extra=[{"tag_name": "android-v0.6", "draft": False, "body": body}])

    def test_draft_preserves_changelog_and_updates_metadata_once(self):
        changelog = "# Changes\n\n- Fix playback 🎧"
        expected = changelog + "\n\nAndroid versionCode: 8\n"
        for body in (changelog, changelog + "\nAndroid versionCode: 7\nAndroid versionCode: 7", expected):
            self.assertEqual(expected, draft_notes(body, 8))
        self.assertEqual("Android versionCode: 8\n", draft_notes(None, 8))

    def test_annotated_tag_uses_commit_instead_of_tag_object(self):
        apk = {"versionName": "0.8", "versionCode": 8}
        refs = "object\trefs/tags/android-v0.8\nhead\trefs/tags/android-v0.8^{}\n"
        with patch("android_release.subprocess.check_output", side_effect=[refs, "[[]]", refs, "[[]]"]):
            self.assertFalse(validate(apk, "owner/repo", "head"))
            with self.assertRaisesRegex(ValueError, "another commit"):
                validate(apk, "owner/repo", "object")

    def test_descriptive_version_lines_survive_draft_and_publication(self):
        text = "Android versionCode: fixed display in settings\nAndroid versionCode: 7 was skipped"
        notes = draft_notes(text + "\r\nAndroid versionCode: 7\r\n", 8)
        self.assertEqual(text + "\n\nAndroid versionCode: 8\n", notes)
        self.assertEqual(8, published_code({"tag_name": "android-v0.8", "body": notes}))

    def test_legacy_release_rejects_conflicting_metadata(self):
        release = {"tag_name": "android-v0.7", "draft": False}
        self.assertEqual(7, published_code(release))
        self.assertEqual(7, published_code(dict(release, body="Android versionCode: 7")))
        for code in (5, 9):
            with self.subTest(code=code), self.assertRaises(ValueError):
                published_code(dict(release, body=f"Android versionCode: {code}"))
