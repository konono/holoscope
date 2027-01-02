"""指定された利用者の予定を同期する

Web のプロセスから `python -m web_runner [--fresh] <利用者 ID>...` で呼ばれる。
`--resend` を付けると、送れなかった通知だけを送り直す
"""

import argparse
import logging
import os
import threading
import time
import traceback
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager

import arrow
from googleapiclient.discovery import build
from googleapiclient.errors import HttpError

from holoscope.health import find_problem
from holoscope.members import load_members

from . import history
from .notify import SEPARATOR, combine, send
from .pace import Limiter
from .source import Source
from .store import LockLost, Stopped, Store, allowed_by
from .sync import CalendarMissing, Disconnected, WebHealth, build_calendar, sync_user

log = logging.getLogger('web_runner')
CLAIM_WAIT = 60
RENEW_SECONDS = 60


def describe(error):
    """例外メッセージは API キーなどを含みうるため、種類と発生場所だけを返す"""
    status = f' (HTTP {error.resp.status})' if isinstance(error, HttpError) else ''
    return f'{type(error).__name__}{status}\n' + ''.join(traceback.format_tb(error.__traceback__))


class Runner:
    def __init__(self, env, fresh, notices_per_second):
        self.env = env
        self.fresh = fresh
        # 全員を同じ時刻で判定する
        self.now = arrow.utcnow()
        self.threads = int(env.get('SYNC_THREADS') or 5)
        # 定期、手動、通知の送り直しは別のプロセスで同時に動くため、合計で上限に収まるように分ける。
        # 上限は Google が1分10,000回、Discord が1秒50回
        self.google = Limiter(6000 if fresh else 2000)
        self.discord = Limiter(notices_per_second * 60)
        self.store = Store(env['DATABASE_PATH'], env['ENCRYPTION_KEY'], allowed_by(env))
        self.health = WebHealth(self.store, env.get('ALERT_WEBHOOK_URL'))
        youtube = build('youtube', 'v3', developerKey=env['YOUTUBE_API_KEY'])
        self.source = Source(youtube, self.health, self.store, fresh)
        self.members = load_members()

    def run(self, user_ids):
        # 同期を先に終わらせてから、残りの通知を待つ
        with self.locks_kept(), ThreadPoolExecutor(self.threads) as self.notifications, \
                ThreadPoolExecutor(self.threads) as users:
            counts = Counter(users.map(self.sync, self.store.oldest_first(user_ids)))
        collected = not self.fresh or self.collect()
        stats_days = int(self.env.get('YOUTUBE_STATS_DAYS') or 29)
        self.store.clean(stats_days)
        self.source.save()
        if self.fresh:
            # この回に取得した結果で、消した行を戻さないように、保存した後に取り直す
            self.refresh_times(stats_days)
        log.info(f'results: {dict(counts)}, YouTube quota used today: {self.source.quota.used}')
        self.report_health()
        if self.fresh:
            self.record_history()
        if not collected and not counts['error']:
            # 同期に失敗した人がいなければ、Web のプロセスは気づけない
            raise SystemExit(1)

    def collect(self):
        """推しを選んだ利用者がいなくても、統計と「配信中」に使う全員分の情報を取得する"""
        try:
            self.source.collect(self.env['YOUTUBE_API_KEY'])
            return True
        except Exception as e:
            log.error(f'could not collect the broadcasts: {describe(e)}')
            return False

    def refresh_times(self, stats_days):
        try:
            self.source.refresh_times(stats_days)
        except Exception as e:
            # 期限まで余裕があるので、次の回に任せる
            log.warning(f'could not refresh the recorded times: {type(e).__name__}')

    def record_history(self):
        try:
            log.info(f'recorded {history.record(self.store)} broadcasts')
        except Exception as e:
            # 記録できなくても、同期は成功とする。次の回で取り直す
            log.error(f'could not record the broadcasts: {describe(e)}')

    def resend(self):
        """送れなかった「もうすぐ開始」の通知を送り直す"""
        unsent = self.store.claim_unsent()
        with self.locks_kept(), ThreadPoolExecutor(self.threads) as notifications:
            for webhook_id, messages in unsent.items():
                notifications.submit(self.resend_to, webhook_id, messages)
        log.info(f'resent notices to {len(unsent)} destinations')

    def resend_to(self, webhook_id, messages):
        webhook = self.store.webhook(webhook_id)
        if webhook:
            self.notify(webhook, messages)

    @contextmanager
    def locks_kept(self):
        """処理が長引いても、別のプロセスが同じ人の同期や同じ通知の送信を始めないようにする"""
        finished = threading.Event()

        def keep():
            while not finished.wait(RENEW_SECONDS):
                try:
                    self.store.renew()
                except Exception as e:
                    log.error(f'could not renew the locks: {describe(e)}')
        threading.Thread(target=keep, daemon=True).start()
        try:
            yield
        finally:
            finished.set()

    def claim(self, user_id):
        # 手動の同期は、定期の同期が同じ人を処理し終えるまで待つ
        deadline = time.monotonic() + (0 if self.fresh else CLAIM_WAIT)
        while not self.store.claim(user_id):
            if time.monotonic() >= deadline:
                return False
            time.sleep(0.5)
        return True

    def sync(self, user_id):
        if not self.claim(user_id):
            return 'busy'
        try:
            return self.sync_claimed(user_id)
        finally:
            self.store.release(user_id)

    def sync_claimed(self, user_id):
        user = None
        try:
            user = self.store.user(user_id)
            if not user:
                return 'skipped'
            status, messages = sync_user(
                user, self.members, self.source, self.store,
                lambda: build_calendar(user.refresh_token, self.env['GOOGLE_CLIENT_ID'],
                                       self.env['GOOGLE_CLIENT_SECRET'], self.google,
                                       lambda: self.store.check_lock(user_id)),
                self.env['YOUTUBE_API_KEY'], self.now, reread=not self.fresh)
            for webhook, texts in messages:
                if texts:
                    self.notifications.submit(self.notify, webhook, texts)
            return status
        except LockLost:
            # 結果は、後から始めたプロセスが保存する
            status = 'busy'
        except Stopped:
            status = 'stopped'
        except Disconnected:
            status = 'disconnected'
            self.store.save_result(user, status, [])
        except CalendarMissing:
            status = 'calendar_missing'
            self.store.save_result(user, status, [])
        except Exception as e:
            # 1人の失敗で、他の人の同期を止めない
            status = 'error'
            log.error(f'user {user_id}: {describe(e)}')
            if user:
                self.store.save_result(user, status)
        return status

    def notify(self, webhook, messages):
        try:
            result = None
            for group in combine(messages):
                chosen = []

                def content():
                    # 送る直前に解除されたり、種類を外されたりした通知は送らない
                    now = self.store.webhook(webhook.id)
                    chosen[:] = [m for m in group if now and m[0] in now.kinds]
                    return SEPARATOR.join(text for _, text, _ in chosen)
                if result != 'gone':
                    result = send(webhook.url, content, self.discord)
                for message in group:
                    if message[2]:
                        self.store.finish_soon(webhook.id, message[2],
                                               sent=result == 'sent' and message in chosen)
            if result == 'gone':
                log.warning(f'destination {webhook.id}: the Discord webhook no longer exists')
                self.store.webhook_gone(webhook)
        except Exception as e:
            log.error(f'destination {webhook.id}: {describe(e)}')

    def report_health(self):
        if 'holodule' not in self.source.lists or self.source.restored:
            return
        ids = self.source.lists['holodule']
        if ids is None:
            problem = 'ホロジュールに接続できませんでした。'
        else:
            problem = find_problem(len(ids), self.health.baseline)
        self.health.report(problem, len(ids or []))


def run(user_ids, env, fresh=True):
    """fresh なら最新の配信情報を取得する。そうでなければ、カレンダーの方を必ず読み直す"""
    Runner(env, fresh, 30 if fresh else 10).run(user_ids)


def resend(env):
    Runner(env, True, 5).resend()


def main():
    parser = argparse.ArgumentParser(prog='web_runner')
    parser.add_argument('--fresh', action='store_true', help='必ず最新の情報を取得する')
    parser.add_argument('--resend', action='store_true', help='同期せず、送れなかった通知だけを送り直す')
    parser.add_argument('user_ids', type=int, nargs='*')
    args = parser.parse_args()
    if args.resend:
        resend(os.environ)
    else:
        run(args.user_ids, os.environ, args.fresh)


if __name__ == '__main__':
    logging.basicConfig(level=logging.INFO, format='%(levelname)s %(name)s: %(message)s')
    logging.getLogger('googleapiclient').setLevel(logging.ERROR)
    # 人数分の配信一覧などが出るため、共通コードのログは警告以上だけにする
    logging.getLogger('holoscope').setLevel(logging.WARNING)
    main()
