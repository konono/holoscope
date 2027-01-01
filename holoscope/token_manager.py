#!/usr/bin/env python
# -*- coding: utf-8 -*-

import base64
import os
import pickle

from google.auth.transport.requests import Request
from google.oauth2.credentials import Credentials
from google_auth_oauthlib.flow import InstalledAppFlow

from .dynamodb import get_table

SCOPES = ['https://www.googleapis.com/auth/calendar']
CLIENT_SECRETS_FILE = 'credentials.json'
TOKEN_FILE = 'token.pickle'


class TokenManager(object):
    """Google の認証情報を DynamoDB (未設定ならローカルのファイル) に保存する"""

    def __init__(self, config, token_type):
        self.token_type = token_type
        self.table = get_table(config)
        self.hash_key_name = config.aws.dynamodb_hash_key_name if self.table else None

    def get_token(self) -> Credentials:
        creds = self._load()
        if not creds.valid:
            creds.refresh(Request())
        return creds

    def authorize(self):
        """ブラウザで認証し、結果を保存する"""
        flow = InstalledAppFlow.from_client_secrets_file(CLIENT_SECRETS_FILE, SCOPES)
        self._save(flow.run_local_server(port=0))

    def _load(self) -> Credentials:
        if self.table:
            item = self.table.get_item(Key={self.hash_key_name: self.token_type})['Item']
            return pickle.loads(base64.b64decode(item['credential'].value))
        if not os.path.exists(TOKEN_FILE):
            self.authorize()
        with open(TOKEN_FILE, 'rb') as file:
            return pickle.load(file)

    def _save(self, creds):
        data = pickle.dumps(creds)
        if self.table:
            self.table.put_item(Item={self.hash_key_name: self.token_type,
                                      'credential': base64.b64encode(data)})
            return
        with open(TOKEN_FILE, 'wb') as file:
            file.write(data)
