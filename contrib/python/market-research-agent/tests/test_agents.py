# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Unit tests for the market research agent."""

import json
from unittest.mock import AsyncMock, MagicMock, patch

import httpx
import pytest
from google.adk.agents import LlmAgent

from app.agent import root_agent
from app.sub_agents.competitor.agent import competitor_agent
from app.sub_agents.gap.agent import gap_agent
from app.sub_agents.location.agent import location_agent
from app.sub_agents.traffic.agent import traffic_agent
from app.tools.places import (
    geocode_address,
    nearby_search,
    place_details,
    text_search,
)

_TEST_LAT = 51.523
_TEST_LNG = -0.073
_PRICE_LEVEL_MODERATE = 2


@pytest.fixture
def mock_httpx():
    """Patch ``httpx.AsyncClient`` and return a function that sets the reply.

    Call it with the JSON payload the API should return; it returns the mock
    client so tests can inspect the request. The class mock is exposed as
    ``respond.client_cls`` for assertions on constructor arguments.
    """
    with patch("httpx.AsyncClient") as mock_client_cls:
        mock_client = AsyncMock()
        mock_client_cls.return_value.__aenter__.return_value = mock_client

        def respond(payload):
            # The response object itself is synchronous (httpx.Response.json()
            # and .raise_for_status() are not coroutines) — only the client's
            # get()/post() calls are async, so mock the response with
            # MagicMock rather than AsyncMock.
            response = MagicMock()
            response.json.return_value = payload
            mock_client.get.return_value = response
            mock_client.post.return_value = response
            return mock_client

        respond.client_cls = mock_client_cls
        yield respond


def _tool_names(tools):
    """Tool names for a mix of plain functions and BaseTool instances.

    ADK stores a bare function passed to `tools=` as-is until it's wrapped
    at run time, so it only has `__name__`; AgentTool/BaseTool instances
    expose `.name` instead.
    """
    return [getattr(t, "name", getattr(t, "__name__", None)) for t in tools]


class TestAgentStructure:
    """Tests that the agent graph is wired correctly."""

    def test_root_agent_is_llm_agent(self):
        assert isinstance(root_agent, LlmAgent)

    def test_root_agent_has_required_tools(self):
        tool_names = _tool_names(root_agent.tools)
        assert "geocode_address" in tool_names
        assert "competitor_agent" in tool_names
        assert "location_agent" in tool_names
        assert "traffic_agent" in tool_names
        assert "gap_agent" in tool_names

    def test_sub_agents_are_llm_agents(self):
        for agent in [
            competitor_agent,
            location_agent,
            traffic_agent,
            gap_agent,
        ]:
            assert isinstance(agent, LlmAgent)

    def test_competitor_agent_tools(self):
        tool_names = _tool_names(competitor_agent.tools)
        assert "nearby_search" in tool_names
        assert "place_details" in tool_names
        assert "text_search" in tool_names

    def test_location_agent_tools(self):
        tool_names = _tool_names(location_agent.tools)
        assert "nearby_search" in tool_names
        assert "geocode_address" in tool_names

    def test_traffic_agent_tools(self):
        tool_names = _tool_names(traffic_agent.tools)
        assert "nearby_search" in tool_names
        assert "place_details" in tool_names

    def test_gap_agent_tools(self):
        tool_names = _tool_names(gap_agent.tools)
        assert "nearby_search" in tool_names
        assert "text_search" in tool_names
        assert "place_details" in tool_names


class TestPlacesTools:
    """Tests for the Google Places API tool functions."""

    @pytest.mark.asyncio
    async def test_geocode_address_returns_json(self, mock_httpx):
        mock_httpx(
            {
                "status": "OK",
                "results": [
                    {
                        "geometry": {
                            "location": {"lat": _TEST_LAT, "lng": _TEST_LNG}
                        },
                        "formatted_address": "15 Shoreditch High St, London",
                    }
                ],
            }
        )

        result = await geocode_address("15 Shoreditch High St, London")
        data = json.loads(result)

        assert data["lat"] == _TEST_LAT
        assert data["lng"] == _TEST_LNG
        assert "formatted_address" in data

    @pytest.mark.asyncio
    async def test_geocode_address_handles_failure(self, mock_httpx):
        mock_httpx({"status": "ZERO_RESULTS", "results": []})

        result = await geocode_address("nonexistent place xyz")
        data = json.loads(result)

        assert "error" in data

    @pytest.mark.asyncio
    async def test_nearby_search_returns_json_list(self, mock_httpx):
        mock_httpx(
            {
                "places": [
                    {
                        "name": "places/abc123",
                        "id": "abc123",
                        "displayName": {"text": "Test Cafe"},
                        "formattedAddress": "1 Test St",
                        "rating": 4.2,
                        "userRatingCount": 150,
                        "priceLevel": "PRICE_LEVEL_MODERATE",
                        "location": {
                            "latitude": _TEST_LAT,
                            "longitude": _TEST_LNG,
                        },
                        "types": ["cafe"],
                    }
                ]
            }
        )

        result = await nearby_search(_TEST_LAT, _TEST_LNG, "cafe")
        places = json.loads(result)

        assert isinstance(places, list)
        assert len(places) == 1
        assert places[0]["name"] == "Test Cafe"
        assert places[0]["price_level"] == _PRICE_LEVEL_MODERATE

    @pytest.mark.asyncio
    async def test_nearby_search_normalizes_business_type(self, mock_httpx):
        """business_type with spaces should be converted to underscores."""
        mock_client = mock_httpx({"places": []})

        await nearby_search(_TEST_LAT, _TEST_LNG, "coffee shop")

        body = mock_client.post.call_args.kwargs["json"]
        assert body["includedTypes"] == ["coffee_shop"]

    @pytest.mark.asyncio
    async def test_http_client_has_timeout(self, mock_httpx):
        mock_httpx({"places": []})

        await nearby_search(_TEST_LAT, _TEST_LNG, "cafe")

        assert mock_httpx.client_cls.call_args.kwargs["timeout"] is not None

    @pytest.mark.asyncio
    @pytest.mark.parametrize("place_id", ["places/ChIJabc-123_x", "ChIJabc"])
    async def test_place_details_accepts_valid_ids(self, mock_httpx, place_id):
        mock_client = mock_httpx({"name": "places/ChIJabc"})

        await place_details(place_id)

        url = mock_client.get.call_args.args[0]
        assert url.endswith("/places/" + place_id.removeprefix("places/"))

    @pytest.mark.asyncio
    @pytest.mark.parametrize(
        "place_id",
        ["../../v2/secret", "places/abc?key=x", "abc#frag", "places/a/b", ""],
    )
    async def test_place_details_rejects_unsafe_ids(self, mock_httpx, place_id):
        mock_client = mock_httpx({})

        result = json.loads(await place_details(place_id))

        assert "error" in result
        mock_client.get.assert_not_called()

    @pytest.mark.asyncio
    async def test_place_details_returns_place_id(self, mock_httpx):
        mock_client = mock_httpx({"name": "places/ChIJabc"})

        data = json.loads(await place_details("places/ChIJabc"))

        assert data["place_id"] == "places/ChIJabc"
        # The API only returns fields named in the mask.
        headers = mock_client.get.call_args.kwargs["headers"]
        assert "name" in headers["X-Goog-FieldMask"].split(",")

    @pytest.mark.asyncio
    @pytest.mark.parametrize(
        ("tool", "args"),
        [
            (geocode_address, ("1 Test St",)),
            (nearby_search, (_TEST_LAT, _TEST_LNG, "cafe")),
            (place_details, ("places/ChIJabc",)),
            (text_search, ("vegan cafe", _TEST_LAT, _TEST_LNG)),
        ],
    )
    @pytest.mark.parametrize("failure", ["status", "timeout"])
    async def test_tools_return_http_errors(
        self, mock_httpx, monkeypatch, tool, args, failure
    ):
        """HTTP failures become JSON errors and never expose the API key."""
        monkeypatch.setenv("GOOGLE_PLACES_API_KEY", "secret-key")
        request = httpx.Request("GET", "https://example.com/?key=secret-key")
        if failure == "status":
            error = httpx.HTTPStatusError(
                f"403 for url {request.url}",
                request=request,
                response=httpx.Response(403, text="denied", request=request),
            )
        else:
            error = httpx.ReadTimeout(f"timeout {request.url}", request=request)
        mock_client = mock_httpx({})
        mock_client.get.return_value.raise_for_status.side_effect = error

        result = await tool(*args)

        assert "error" in json.loads(result)
        assert "secret-key" not in result
