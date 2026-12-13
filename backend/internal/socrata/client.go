package socrata

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Trip holds the columns we need from the Chicago TNP trips dataset.
// Socrata returns numbers as strings; missing values are omitted.
type Trip struct {
	TripID              string `json:"trip_id"`
	TripStartTimestamp  string `json:"trip_start_timestamp"`
	PickupCommunityArea string `json:"pickup_community_area"`
	Fare                string `json:"fare"`
	Tip                 string `json:"tip"`
}

type Client struct {
	BaseURL  string
	AppToken string
	HTTP     *http.Client
}

func NewClient(baseURL, appToken string) *Client {
	return &Client{BaseURL: baseURL, AppToken: appToken, HTTP: &http.Client{Timeout: 2 * time.Minute}}
}

// FetchPage pages through the dataset as Socrata recommends: $limit + $offset
// with a stable $order (:id), so consecutive pages never overlap or skip rows.
func (c *Client) FetchPage(ctx context.Context, offset int64, limit int, where string) ([]Trip, error) {
	q := url.Values{}
	q.Set("$select", "trip_id,trip_start_timestamp,pickup_community_area,fare,tip")
	q.Set("$order", ":id")
	q.Set("$limit", strconv.Itoa(limit))
	q.Set("$offset", strconv.FormatInt(offset, 10))
	if where != "" {
		q.Set("$where", where)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if c.AppToken != "" {
		req.Header.Set("X-App-Token", c.AppToken)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request socrata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("socrata returned %d: %s", resp.StatusCode, body)
	}
	var trips []Trip
	if err := json.NewDecoder(resp.Body).Decode(&trips); err != nil {
		return nil, fmt.Errorf("decode socrata response: %w", err)
	}
	return trips, nil
}
