import os
import tempfile
import unittest

import no_model_use


def problems(text):
    with tempfile.TemporaryDirectory() as directory:
        path = os.path.join(directory, "w.yaml")
        with open(path, "w", encoding="utf-8") as handle:
            handle.write(text)
        return no_model_use.problems_in(path)


class NoModelUseTest(unittest.TestCase):
    def test_a_plain_workflow_passes(self):
        self.assertEqual(problems("jobs:\n  check:\n    runs-on: ubuntu-latest\n    steps:\n      - run: make check\n"), [])

    def test_a_live_switch_fails(self):
        self.assertEqual(len(problems("env:\n  AGENTRY_LIVE_HOSTED: '1'\n")), 1)

    def test_the_keychain_switch_is_allowed(self):
        self.assertEqual(problems("      - run: AGENTRY_LIVE_KEYCHAIN=1 go test ./...\n"), [])

    def test_a_provider_secret_fails(self):
        self.assertEqual(len(problems("env:\n  KEY: ${{ secrets.ANTHROPIC_API_KEY }}\n")), 1)
        self.assertEqual(len(problems("      - run: echo $OPENAI_API_KEY\n")), 1)
        self.assertEqual(len(problems("env:\n  LLM_TEST_URL: x\n")), 1)

    def test_comments_are_ignored(self):
        self.assertEqual(problems("# AGENTRY_LIVE_X and OPENAI_API_KEY are not set here\nenv:\n  A: b  # ANTHROPIC_API_KEY\n"), [])

    def test_unrelated_keys_pass(self):
        self.assertEqual(problems("env:\n  GITHUB_TOKEN: x\n  VULTR_API_KEY: y\n  RUNS_MODEL_VULTR_API_KEY: z\n"), [])


if __name__ == "__main__":
    unittest.main()
