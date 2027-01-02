"""Discord への通知。1回の同期の通知は、1人分をまとめて送る"""

import logging
import time

import requests

from holoscope.notifier import DISCORD_MAX_LENGTH

log = logging.getLogger(__name__)
RETRIES = 3
MAX_WAIT = 30
SEPARATOR = '\n\n'


def combine(messages):
    """(種類, 本文, 送信記録のキー) の列を、つなげても Discord の文字数の上限に収まる組に分ける"""
    groups, length = [], DISCORD_MAX_LENGTH
    for kind, text, key in messages:
        text = text[:DISCORD_MAX_LENGTH]
        length += len(SEPARATOR) + len(text)
        if length > DISCORD_MAX_LENGTH:
            groups.append([])
            length = len(text)
        groups[-1].append((kind, text, key))
    return groups


def send(webhook_url, content, limiter):
    """'sent'、'failed'、送り先が Discord で削除されていたら 'gone' を返す

    content は送信の直前に毎回呼ばれ、今送ってよい本文を返す。空なら送らずに 'stopped' を返す
    """
    for attempt in range(RETRIES):
        limiter.wait()
        text = content()
        if not text:
            return 'stopped'
        try:
            # 配信タイトルに @everyone 等が含まれてもメンションさせない
            response = requests.post(
                webhook_url, json={'content': text, 'allowed_mentions': {'parse': []}},
                timeout=(3.0, 7.5))
        except requests.RequestException as e:
            # 例外メッセージには秘密情報である Webhook URL が含まれるため、型名だけを記録する
            log.error(f'Failed to send a message to Discord: {type(e).__name__}')
            if isinstance(e, requests.ReadTimeout):
                # 届いている可能性が高いので、続けては送らない
                return 'failed'
            time.sleep(attempt + 1)
            continue
        if response.ok:
            return 'sent'
        log.error(f'Failed to send a message to Discord: HTTP {response.status_code}')
        if response.status_code in (401, 404):
            return 'gone'
        if response.status_code == 429:
            # 制限を無視して送り続けると、IP アドレスごと止められる
            try:
                seconds = float(response.headers.get('Retry-After', 1))
            except ValueError:
                seconds = 1
            limiter.pause(min(seconds, MAX_WAIT))
        elif response.status_code >= 500:
            time.sleep(attempt + 1)
        else:
            return 'failed'
    return 'failed'
