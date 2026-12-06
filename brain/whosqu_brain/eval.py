"""Score engine retrieval results against generated cases."""


def evaluate(
    cases: list, results: list, min_recall: float = 0.8, min_rejection: float = 1.0
) -> dict:
    if (
        len(cases) != len(results)
        or not cases
        or not 0 <= min_recall <= 1
        or not 0 <= min_rejection <= 1
    ):
        raise ValueError("invalid evaluation")
    # Go encodes a nil hit list as JSON null.
    pairs = [(case, [] if hits is None else hits) for case, hits in zip(cases, results)]
    positive = [(c, r) for c, r in pairs if c["expected_ordinal"] >= 0]
    negative = [(c, r) for c, r in pairs if c["expected_ordinal"] == -1]
    if not positive or not negative:
        raise ValueError("positive and rejection cases required")
    recall = sum(c["expected_ordinal"] in r for c, r in positive) / len(positive)
    rejection = sum(not r for _, r in negative) / len(negative)
    passed = recall >= min_recall and rejection >= min_rejection
    return {
        "recall": recall,
        "rejection": rejection,
        "passed": passed,
        "status": "ready" if passed else "draft",
    }
