"""全スレッドの呼び出し回数を抑え、制限された時は間隔を空けて再試行する"""

import random
import threading
import time

from googleapiclient.errors import HttpError
from googleapiclient.http import HttpRequest

RETRIES = 4


class Limiter:
    """wait() から戻る間隔を、全スレッド合わせて一定以上に保つ"""

    def __init__(self, per_minute):
        self.interval = 60 / per_minute
        self._next = 0.0
        self._lock = threading.Lock()

    def wait(self):
        with self._lock:
            now = time.monotonic()
            at = max(now, self._next)
            self._next = at + self.interval
        time.sleep(at - now)

    def pause(self, seconds):
        """全スレッドの次の呼び出しを、指定した秒数だけ止める"""
        with self._lock:
            self._next = max(self._next, time.monotonic() + seconds)


def is_retryable(error, method):
    if error.resp.status == 429 or error.resp.status == 403 and b'ateLimitExceeded' in error.content:
        return True
    # 登録は、失敗と返ってきても成功していることがある。二重登録を避けるため再試行しない
    return error.resp.status >= 500 and method != 'POST'


def paced_request(limiter, check=lambda: None):
    """Google の API クライアントに渡す、回数を抑えたリクエストのクラスを返す

    check は送信の直前に毎回呼ばれ、続けてはいけない時に例外を投げる
    """
    class PacedRequest(HttpRequest):
        def execute(self, http=None, num_retries=0):
            for attempt in range(RETRIES + 1):
                limiter.wait()
                check()
                try:
                    return super().execute(http=http)
                except HttpError as e:
                    if attempt == RETRIES or not is_retryable(e, self.method):
                        raise
                time.sleep(2 ** attempt + random.random())
    return PacedRequest
