#!/usr/bin/env python3
"""Preview and reversibly exclude Tester commits from CodeCount's default statistics."""
import argparse
import os
import sqlite3
import sys
import tempfile
from contextlib import closing
from datetime import datetime, timezone
from pathlib import Path

EXPECTED = 226
TARGET = "author_name='Tester' AND status='active'"
COLUMNS = "repo_name, commit_sha, author_email, employee_id, reconcile_note, updated_at"
MARKER = "manual:exclude_tester:"


def connect(path, write=False):
    # Do not create an empty database if the operator selected the wrong path.
    return sqlite3.connect(path.resolve().as_uri() + ("?mode=rw" if write else "?mode=ro"),
                           uri=True, timeout=10)


def selection(db):
    return db.execute("SELECT " + COLUMNS + " FROM commits WHERE " + TARGET +
                      " ORDER BY repo_name,commit_sha").fetchall()


def preview(db, rows):
    print("Tester 有效提交数：{}，预计 {} 次。".format(len(rows), EXPECTED))
    for row in db.execute("""
        SELECT author_email,employee_id,repo_name,count(*),min(committed_at),max(committed_at)
        FROM commits WHERE """ + TARGET + " GROUP BY 1,2,3 ORDER BY 4 DESC"):
        print("邮箱 {!r}  工号 {!r}  仓库 {!r}  {} 次  {} 至 {}".format(*row))
    if len(rows) != EXPECTED or len({r[2:4] for r in rows}) != 1:
        raise ValueError("数量不符或邮箱、工号不唯一，请先核对成员明细。")
    email = rows[0][2]
    if not email.strip():
        raise ValueError("没有可验证的邮箱，请先核对提交明细。")
    # The dashboard groups by email and may split a squash by line author.
    if db.execute("""
        SELECT 1 FROM commits WHERE status='active' AND author_email=?
        AND author_name!='Tester' LIMIT 1""", (email,)).fetchone():
        raise ValueError("其他姓名也使用这个邮箱，请先核对身份。")
    if db.execute("""
        SELECT 1 FROM commits c WHERE c.status='active' AND (
            (c.author_email=? AND (c.reconcile_note LIKE 'gitlab_mr_squash%' OR EXISTS (
                SELECT 1 FROM commit_lines l WHERE l.repo_name=c.repo_name
                AND l.commit_sha=c.commit_sha AND l.author_email NOT IN ('',?)
            ))) OR (c.reconcile_note LIKE 'gitlab_mr_squash%' AND EXISTS (
                SELECT 1 FROM commit_lines l WHERE l.repo_name=c.repo_name
                AND l.commit_sha=c.commit_sha AND l.author_email=?
            ))
        ) LIMIT 1""", (email, email, email)).fetchone():
        raise ValueError("涉及多人归属或 Squash，请单独核对，避免影响其他成员。")
    return email


def backup(path):
    fd, filename = tempfile.mkstemp(prefix="before-tester-", suffix=".db", dir=str(path.parent))
    os.close(fd)
    dest = Path(filename)
    with closing(connect(path)) as src, closing(connect(dest, True)) as copy:
        src.backup(copy)
        if copy.execute("PRAGMA quick_check").fetchall() != [("ok",)]:
            raise ValueError("备份校验失败。")
    print("备份文件：{}".format(dest), flush=True)
    return dest


def apply(path, rows):
    with closing(connect(path, True)) as db, db:
        db.execute("BEGIN IMMEDIATE")
        if selection(db) != rows:
            raise ValueError("预览后记录发生了变化，请重新核对。")
        preview(db, rows)
        dest = backup(path)
        now = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        changed = db.execute("UPDATE commits SET status='superseded',reconcile_note=?,"
                             "updated_at=? WHERE " + TARGET, (MARKER + dest.name, now))
        if changed.rowcount != EXPECTED or selection(db):
            raise ValueError("更新数量不符。")
    print("已作废 {} 次提交。刷新默认看板即可。".format(EXPECTED))
    print("需要撤销时使用 --undo 并传入上面备份文件的完整路径。")


def undo(path, dest):
    with closing(connect(dest)) as old:
        rows = selection(old)
    if len(rows) != EXPECTED:
        raise ValueError("备份中的提交数量不符。")
    # Restore only this batch. Never overwrite newer reports with an old DB.
    with closing(connect(path, True)) as db, db:
        db.execute("BEGIN IMMEDIATE")
        for repo, sha, email, employee, note, _ in rows:
            changed = db.execute("""
                UPDATE commits SET status='active',reconcile_note=?,updated_at=?
                WHERE repo_name=? AND commit_sha=? AND author_name='Tester'
                AND author_email=? AND employee_id=? AND status='superseded'
                AND reconcile_note=?""", (note, datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
                                          repo, sha, email, employee, MARKER + dest.name))
            if changed.rowcount != 1:
                raise ValueError("批次标记或记录不匹配，无法安全撤销。")
    print("已恢复 {} 次提交。".format(EXPECTED))


def main():
    if sys.version_info < (3, 7):
        raise ValueError("请使用 Python 3.7 或更高版本。")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--db", type=Path, default=os.environ.get("CODECOUNT_DB", "./data/codecount-server.db"))
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--apply", action="store_true", help="核对后输入邮箱，备份并作废")
    mode.add_argument("--undo", type=Path, metavar="BACKUP", help="用原始备份撤销本批作废")
    args = parser.parse_args()
    path = args.db.resolve()
    print("数据库：{}".format(path))
    if args.undo:
        undo(path, args.undo.resolve())
        return
    with closing(connect(path)) as db:
        db.execute("BEGIN")
        rows = selection(db)
        email = preview(db, rows)
    if not args.apply:
        print("仅预览，未修改统计。确认全部为测试提交后，追加 --apply 执行。")
        return
    if input("确认以上全部是测试提交，请输入完整邮箱，直接回车取消：").strip() != email:
        raise ValueError("邮箱未确认。")
    apply(path, rows)


if __name__ == "__main__":
    try:
        main()
    except (OSError, sqlite3.Error, ValueError, EOFError, KeyboardInterrupt) as error:
        sys.exit("已停止：{}".format(error))
