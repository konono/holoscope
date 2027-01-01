import base64
import pickle
from unittest.mock import patch

import pytest
from boto3.dynamodb.types import Binary
from google.oauth2.credentials import Credentials

from holoscope import dynamodb
from holoscope.token_manager import TokenManager


@pytest.fixture
def table(config):
    config.aws.dynamodb_table = 'holoscope'
    with patch('holoscope.dynamodb.boto3.resource') as resource:
        yield resource.return_value.Table.return_value


def test_dynamodb_uses_the_default_credentials(config):
    config.aws.dynamodb_table = 'holoscope'
    with patch('holoscope.dynamodb.boto3.resource') as resource:
        dynamodb.get_table(config)
    resource.assert_called_once_with('dynamodb')


def test_dynamodb_is_optional(config):
    assert dynamodb.get_table(config) is None


def test_authorized_token_can_be_loaded_and_refreshed(config, table):
    manager = TokenManager(config, 'google_calendar')
    creds = Credentials(None, refresh_token='r', token_uri='u', client_id='i', client_secret='s')
    with patch('holoscope.token_manager.InstalledAppFlow') as flow:
        flow.from_client_secrets_file.return_value.run_local_server.return_value = creds
        manager.authorize()
    item = table.put_item.call_args.kwargs['Item']
    assert item['hashKey'] == 'google_calendar'
    table.get_item.return_value = {'Item': {**item, 'credential': Binary(item['credential'])}}
    with patch.object(Credentials, 'refresh') as refresh:
        assert manager.get_token().refresh_token == 'r'
    refresh.assert_called_once()


def test_existing_token_format(config, table):
    creds = Credentials('t', refresh_token='r')
    table.get_item.return_value = {'Item': {'credential': Binary(base64.b64encode(pickle.dumps(creds)))}}
    assert TokenManager(config, 'google_calendar').get_token().token == 't'
    table.put_item.assert_not_called()


def test_file_is_used_without_dynamodb(config, tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    (tmp_path / 'token.pickle').write_bytes(pickle.dumps(Credentials('t')))
    assert TokenManager(config, 'google_calendar').get_token().token == 't'
