import unittest

from android_release import check_release


class ReleaseTest(unittest.TestCase):
    def check(self, code=8, tags=None, extra=()):
        releases = [{"tag_name": "android-v0.7", "draft": False}, *extra]
        return check_release("0.8", code, "head", releases, tags or {}, lambda tag: 7)

    def test_new_and_retry(self):
        self.assertEqual(self.check(), "android-v0.8")
        self.assertEqual(self.check(tags={"android-v0.8": "head"}), "android-v0.8")
        draft = {"tag_name": "android-v0.8", "draft": True, "target_commitish": "head"}
        self.assertEqual(self.check(extra=[draft]), "android-v0.8")
        with self.assertRaises(ValueError):
            self.check(extra=[dict(draft, target_commitish="other")])

    def test_reject_wrong_commit_or_published_tag(self):
        with self.assertRaises(ValueError):
            self.check(tags={"android-v0.8": "other"})
        with self.assertRaises(ValueError):
            self.check(extra=[{"tag_name": "android-v0.8", "draft": False}])

    def test_version_code_must_increase(self):
        for code in (6, 7):
            with self.assertRaises(ValueError):
                self.check(code)
