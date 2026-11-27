"""Builds the demo's company corpus from EnterpriseRAG-Bench (Hugging Face, MIT).

EnterpriseRAG-Bench (https://huggingface.co/datasets/onyx-dot-app/EnterpriseRAG-Bench)
is the internal knowledge of "Redwood Inference", an AI inference company that
doesn't exist: ~512k synthetic documents from Confluence, GitHub, Jira, Linear,
Slack, Gmail, ... and 500 questions with gold answers. No foundation model has
seen it, so a correct answer can only come from retrieval.

This takes the engineering part (Confluence, GitHub, Jira, Linear): every
question answered only by those sources, the documents those answers come from,
some unanswerable questions (info_not_found), and a seeded sample of other
engineering documents as distractors, so search has to find the right ones.

    python prepare.py OUT_DIR [--distractors 600] [--seed 42]

writes OUT_DIR/corpus.jsonl and OUT_DIR/questions.jsonl. Needs duckdb; run it
with prepare.sh, which runs it in a container. The documents file is 1.4 GB in
one row group: duckdb streams the columns it needs (about a minute).
"""

import argparse
import json
import os

import duckdb

REPO = "https://huggingface.co/datasets/onyx-dot-app/EnterpriseRAG-Bench/resolve/main/data"
SOURCES = ["confluence", "github", "jira", "linear"]


def main():
    p = argparse.ArgumentParser()
    p.add_argument("out")
    p.add_argument("--distractors", type=int, default=600)
    p.add_argument("--unanswerable", type=int, default=10)
    p.add_argument("--seed", type=int, default=42)
    a = p.parse_args()

    db = duckdb.connect()
    db.sql("INSTALL httpfs; LOAD httpfs")
    src = "[" + ",".join(f"'{s}'" for s in SOURCES) + "]"

    # Questions: answered by engineering sources only, plus a few that the
    # corpus can't answer (the agent should say so, not invent it).
    db.sql(f"""CREATE TABLE q AS
        SELECT * FROM '{REPO}/questions/test.parquet'
        WHERE (len(source_types) > 0 AND list_has_all({src}, source_types))""")
    db.sql(f"""INSERT INTO q
        SELECT * FROM '{REPO}/questions/test.parquet'
        WHERE question_type = 'info_not_found'
        ORDER BY hash(question_id || '{a.seed}') LIMIT {a.unanswerable}""")
    db.sql("CREATE TABLE gold AS SELECT DISTINCT unnest(expected_doc_ids) AS doc_id FROM q")

    # Distractors: a seeded sample of the other engineering documents, chosen
    # on the small columns before the content is read.
    docs = f"'{REPO}/documents/test.parquet'"
    db.sql(f"""CREATE TABLE pick AS
        SELECT doc_id FROM gold
        UNION
        (SELECT doc_id FROM {docs}
         WHERE source_type IN {tuple(SOURCES)} AND doc_id NOT IN (SELECT doc_id FROM gold)
         ORDER BY hash(doc_id || '{a.seed}') LIMIT {a.distractors})""")
    db.sql(f"""CREATE TABLE corpus AS
        SELECT doc_id, source_type, title, content FROM {docs}
        WHERE doc_id IN (SELECT doc_id FROM pick) ORDER BY doc_id""")

    missing = db.execute("SELECT count(*) FROM gold WHERE doc_id NOT IN (SELECT doc_id FROM corpus)").fetchone()[0]
    if missing:
        raise SystemExit(f"{missing} expected documents are not in the documents file")

    os.makedirs(a.out, exist_ok=True)
    with open(os.path.join(a.out, "corpus.jsonl"), "w") as f:
        for doc_id, source_type, title, content in db.execute("SELECT * FROM corpus").fetchall():
            f.write(json.dumps({"doc_id": doc_id, "source_type": source_type, "title": title, "content": content}) + "\n")
    with open(os.path.join(a.out, "questions.jsonl"), "w") as f:
        rows = db.sql("""SELECT question_id, question_type, source_types, question, gold_answer, expected_doc_ids
                         FROM q ORDER BY question_id""").fetchall()
        for qid, qtype, sources, question, gold, expected in rows:
            f.write(json.dumps({"id": qid, "type": qtype, "sources": sources, "question": question,
                                "gold_answer": gold, "expected_doc_ids": expected}) + "\n")

    n, chars = db.execute("SELECT count(*), sum(length(content)) FROM corpus").fetchone()
    g = db.execute("SELECT count(*) FROM gold").fetchone()[0]
    print(f"{a.out}: {n} documents ({g} that answer a question, {n - g} distractors, {chars / 1e6:.1f}M characters), "
          f"{len(rows)} questions")
    for t, c in db.execute("SELECT type, count(*) FROM (SELECT question_type AS type FROM q) GROUP BY 1 ORDER BY 2 DESC").fetchall():
        print(f"  {t:26} {c}")


if __name__ == "__main__":
    main()
