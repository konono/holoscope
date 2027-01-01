"""Discord への通知。1回の同期の通知は、1人分をまとめて送る"""

import logging

import requests

from holoscope.notifier import DISCORD_MAX_LENGTH

log = logging.getLogger(__name__)
RETRIES = 3
MAX_WAIT = 30


def combine(messages):
    """Discord の文字数の上限に収まるように、通知をまとめる"""
    combined = []
    for message in messages:
        message = message[:DISCORD_MAX_LENGTH]
        if combined and len(combined[-1]) + 2 + len(message) <= DISCORD_MAX_LENGTH:
            combined[-1] += '\n\n' + message
        else:
            combined.append(message)
    return combined


def send(webhook_url, messages, limiter):
    """送り先が Discord で削除されていたら False を返す"""
    for content in combine(messages):
        for attempt in range(RETRIES):
            limiter.wait()
            try:
                # 配信タイトルに @everyone 等が含まれてもメンションさせない
                response = requests.post(
                    webhook_url, json={'content': content, 'allowed_mentions': {'parse': []}},
                    timeout=(3.0, 7.5))
            except requests.RequestException as e:
                # 例外メッセージには秘密情報である Webhook URL が含まれるため、型名だけを記録する
                log.error(f'Failed to send a message to Discord: {type(e).__name__}')
                break
            if response.ok:
                break
            if response.status_code in (401, 404):
                return False
            if response.status_code != 429:
                log.error(f'Failed to send a message to Discord: HTTP {response.status_code}')
                break
            try:
                seconds = float(response.headers.get('Retry-After', 1))
            except ValueError:
                seconds = 1
            # 制限を無視して送り続けると、IP アドレスごと止められる
            limiter.pause(min(seconds, MAX_WAIT))
        else:
            log.error('Failed to send a message to Discord: rate limited')
    return True
