"""指定された利用者の予定を同期する

Web のプロセスから `python -m web_runner [--fresh] <利用者 ID>...` で呼ばれる
"""

import argparse
import logging
import os
import traceback

from googleapiclient.discovery import build
from googleapiclient.errors import HttpError

from holoscope.health import find_problem
from holoscope.members import load_members

from .source import Source
from .store import Store
from .sync import CalendarMissing, Disconnected, WebHealth, build_calendar, sync_user

log = logging.getLogger('web_runner')


def describe(error):
    """例外メッセージは API キーなどを含みうるため、種類と発生場所だけを返す"""
    status = f' (HTTP {error.resp.status})' if isinstance(error, HttpError) else ''
    return f'{type(error).__name__}{status}\n' + ''.join(traceback.format_tb(error.__traceback__))


def run(user_ids, env, fresh=True):
    """fresh が False なら、少し前に取得した結果があれば使い回す"""
    store = Store(env['DATABASE_PATH'], env['ENCRYPTION_KEY'])
    health = WebHealth(store, env.get('ALERT_WEBHOOK_URL'))
    source = Source(build('youtube', 'v3', developerKey=env['YOUTUBE_API_KEY']), health, store, fresh)
    members = load_members()
    for user_id in user_ids:
        sync_one(user_id, env, members, source, store)
    source.save()
    log.info(f'YouTube quota used today: {source.quota.used}')
    if 'holodule' in source.lists and not source.restored:
        ids = source.lists['holodule']
        if ids is None:
            problem = 'ホロジュールに接続できませんでした。'
        else:
            problem = find_problem(len(ids), health.baseline)
        health.report(problem, len(ids or []))


def sync_one(user_id, env, members, source, store):
    user = None
    try:
        user = store.user(user_id)
        if not user:
            return
        service = build_calendar(
            user.refresh_token, env['GOOGLE_CLIENT_ID'], env['GOOGLE_CLIENT_SECRET'])
        status = sync_user(user, members, source, store, service, env['YOUTUBE_API_KEY'])
    except Disconnected:
        status = 'disconnected'
        store.save_result(user, status, [])
    except CalendarMissing:
        status = 'calendar_missing'
        store.save_result(user, status, [])
    except Exception as e:
        # 1人の失敗で、他の人の同期を止めない
        status = 'error'
        log.error(f'user {user_id}: {describe(e)}')
        if user:
            store.save_result(user, status)
    log.info(f'user {user_id}: {status}')


def main():
    parser = argparse.ArgumentParser(prog='web_runner')
    parser.add_argument('--fresh', action='store_true', help='必ず最新の情報を取得する')
    parser.add_argument('user_ids', type=int, nargs='+')
    args = parser.parse_args()
    run(args.user_ids, os.environ, args.fresh)


if __name__ == '__main__':
    logging.basicConfig(level=logging.INFO, format='%(levelname)s %(name)s: %(message)s')
    logging.getLogger('googleapiclient').setLevel(logging.ERROR)
    main()
