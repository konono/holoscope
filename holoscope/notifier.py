#!/usr/bin/env python
# -*- coding: utf-8 -*-

import logging
import requests

log = logging.getLogger(__name__)

DISCORD_MAX_LENGTH = 2000


class DiscordNotifier(object):
    """Discord の Webhook にメッセージを送る。webhook_url が無ければ何もしない"""

    def __init__(self, webhook_url=None):
        self.webhook_url = webhook_url

    def send(self, message) -> bool:
        if not self.webhook_url:
            log.debug('Discord webhook is not configured.')
            return False
        try:
            response = requests.post(
                self.webhook_url,
                # 配信タイトルに @everyone 等が含まれてもメンションさせない
                json={'content': message[:DISCORD_MAX_LENGTH], 'allowed_mentions': {'parse': []}},
                timeout=(3.0, 7.5))
        except requests.RequestException as e:
            # 例外メッセージには秘密情報である Webhook URL が含まれるため、型名だけを記録する
            log.error(f'Failed to send a message to Discord: {type(e).__name__}')
            return False
        if not response.ok:
            log.error(f'Failed to send a message to Discord: HTTP {response.status_code}')
            return False
        return True
