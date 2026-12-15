import unittest

import monitor


def render_problem_message(results, reference_ocp):
    blocks = monitor.build_train_message_blocks(
        "mce",
        "5.1",
        results,
        mention="<!subteam^TEAMID>",
        reference_ocp=reference_ocp,
    )
    return "\n".join(block["text"]["text"] for block in blocks)


class BuildTrainMessageProblemTests(unittest.TestCase):
    def test_problem_path_reports_worst_red_staleness_and_mention(self):
        results = [
            {
                "ocp": "4.21",
                "status": monitor.RESULT_OK,
                "days": 1,
                "nvr": "reference-build",
                "last_modified": "Mon, 14 Dec 2026 00:00:00 -0000",
            },
            {"ocp": "4.22", "status": monitor.RESULT_STALE, "days": 10},
            {"ocp": "4.23", "status": monitor.RESULT_ERROR, "days": 0},
        ]

        message = render_problem_message(results, reference_ocp="4.21")

        self.assertIn("Monitor needs attention", message)
        self.assertIn(
            "Worst known staleness: :red_circle: red — 10 business days since last build.",
            message,
        )
        self.assertIn("<!subteam^TEAMID>", message)
        self.assertIn("1 business day ago", message)
        self.assertNotIn("Build is healthy", message)

    def test_problem_path_reports_staleness_when_reference_is_missing(self):
        results = [
            {"ocp": "4.21", "status": monitor.RESULT_MISSING, "days": 0},
            {"ocp": "4.22", "status": monitor.RESULT_STALE, "days": 4},
            {"ocp": "4.23", "status": monitor.RESULT_ERROR, "days": 0},
        ]

        message = render_problem_message(results, reference_ocp="4.21")

        self.assertIn(
            "Worst known staleness: :large_orange_circle: orange — 4 business days since last build.",
            message,
        )
        self.assertIn("<!subteam^TEAMID>", message)
        self.assertNotIn("Last successful build", message)

    def test_problem_path_does_not_assign_staleness_when_no_variant_is_known(self):
        results = [
            {"ocp": "4.21", "status": monitor.RESULT_ERROR, "days": 0},
            {"ocp": "4.22", "status": monitor.RESULT_MISSING, "days": 0},
        ]

        message = render_problem_message(results, reference_ocp="4.21")

        self.assertIn("Monitor needs attention", message)
        self.assertNotIn("Worst known staleness", message)
        self.assertNotIn(":large_green_circle:", message)


if __name__ == "__main__":
    unittest.main()
