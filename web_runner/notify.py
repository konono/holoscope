"""Discord への通知。1回の同期の通知は、1人分をまとめて送る"""

import logging
import time

import requests

from holoscope.notifier import DISCORD_MAX_LENGTH

log = logging.getLogger(__name__)
RETRIES = 3
MAX_WAIT = 30


def combine(messages):
    """(本文, 印) の列を、Discord の文字数の上限に収まる (本文, 印の一覧) にまとめる"""
    combined = []
    for text, key in messages:
        text = text[:DISCORD_MAX_LENGTH]
        if combined and len(combined[-1][0]) + 2 + len(text) <= DISCORD_MAX_LENGTH:
            combined[-1][0] += '\n\n' + text
        else:
            combined.append([text, []])
        if key:
            combined[-1][1].append(key)
    return combined


def send(webhook_url, content, limiter, active):
    """'sent'、'failed'、送り先が Discord で削除されていたら 'gone' を返す

    active は送信の直前に毎回呼ばれ、False なら送らずに 'stopped' を返す
    """
    for attempt in range(RETRIES):
        limiter.wait()
        if not active():
            return 'stopped'
        try:
            # 配信タイトルに @everyone 等が含まれてもメンションさせない
            response = requests.post(
                webhook_url, json={'content': content, 'allowed_mentions': {'parse': []}},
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
