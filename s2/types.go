package s2

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"
)

// Access token ID.
// It must be unique to the account and between 1 and 96 bytes in length, and must not contain NUL bytes.
type AccessTokenID string

// Basin name which must be globally unique.
// It can be between 8 and 48 characters in length, and comprise lowercase letters, numbers and hyphens.
// It cannot begin or end with a hyphen.
type BasinName string

// Stream name that is unique to the basin.
// A new stream's name can be between 1 and 253 bytes in length, and must not contain NUL bytes.
// Older streams can have names up to 512 bytes.
type StreamName string

// LocationName identifies where a basin is placed.
// Locations are defined by the service and may include public or account-private placements,
// so discover available values with [LocationsClient.List] or [LocationsClient.GetDefault].
//
// See https://s2.dev/docs/concepts/basins#location.
type LocationName string

// Encryption algorithm.
type EncryptionAlgorithm string

// Unit of a metric value.
type MetricUnit string

// Interval that timeseries metrics are aggregated over.
type TimeseriesInterval string

// Account-level metric sets. [AccountMetricSetEstimatedBillableUsage] returns
// estimated USD per billing dimension and as a total series, by hour (the
// default) or day, over finalized hours. Daily points may be partial.
type AccountMetricSet string

// Basin-level metric sets.
type BasinMetricSet string

// Stream-level metric sets.
type StreamMetricSet string

// How a stream handles record timestamps.
type TimestampingMode string

// Outcome of an ensure call.
type ProvisionResult string

const (
	// AEGIS-256
	EncryptionAlgorithmAegis256 EncryptionAlgorithm = "aegis-256"
	// AES-256-GCM
	EncryptionAlgorithmAes256Gcm EncryptionAlgorithm = "aes-256-gcm"
)

const (
	MetricUnitBytes      MetricUnit = "bytes"
	MetricUnitOperations MetricUnit = "operations"
	MetricUnitUSD        MetricUnit = "usd"
)

const (
	TimeseriesIntervalMinute TimeseriesInterval = "minute"
	TimeseriesIntervalHour   TimeseriesInterval = "hour"
	TimeseriesIntervalDay    TimeseriesInterval = "day"
)

const (
	AccountMetricSetActiveBasins           AccountMetricSet = "active-basins"
	AccountMetricSetAccountOps             AccountMetricSet = "account-ops"
	AccountMetricSetEstimatedBillableUsage AccountMetricSet = "estimated-billable-usage"
	// One RecordMetric per given access token, outcome and source address,
	// for its most recent use. Covers up to the 10 most recently used
	// addresses per token and outcome, and leaves out tokens with no recorded
	// use. May lag by a couple of minutes.
	AccountMetricSetTokenActivity AccountMetricSet = "token-activity"
)

const (
	BasinMetricSetStorage          BasinMetricSet = "storage"
	BasinMetricSetAppendOps        BasinMetricSet = "append-ops"
	BasinMetricSetReadOps          BasinMetricSet = "read-ops"
	BasinMetricSetReadThroughput   BasinMetricSet = "read-throughput"
	BasinMetricSetAppendThroughput BasinMetricSet = "append-throughput"
	BasinMetricSetBasinOps         BasinMetricSet = "basin-ops"
)

const (
	StreamMetricSetStorage StreamMetricSet = "storage"
)

const (
	TimestampingModeClientPrefer  TimestampingMode = "client-prefer"
	TimestampingModeClientRequire TimestampingMode = "client-require"
	TimestampingModeArrival       TimestampingMode = "arrival"
)

const (
	// ProvisionResultCreated indicates the resource was newly created.
	ProvisionResultCreated ProvisionResult = "created"
	// ProvisionResultUpdated indicates the resource already existed and now matches the requested config.
	ProvisionResultUpdated ProvisionResult = "updated"
	// ProvisionResultNoop indicates the resource already existed and no write was performed.
	ProvisionResultNoop ProvisionResult = "noop"
)

// An access token, as listed.
type AccessTokenInfo struct {
	// Access token ID.
	ID AccessTokenID `json:"id"`
	// Access token scope.
	Scope AccessTokenScope `json:"scope"`
	// Namespace streams based on the configured stream-level scope.
	AutoPrefixStreams bool `json:"auto_prefix_streams,omitempty"`
	// Expiration time.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Network policy the token is restricted by, if any.
	NetworkPolicy *string `json:"network_policy,omitempty"`
}

// Access token scope.
type AccessTokenScope struct {
	// Token IDs allowed.
	AccessTokens *ResourceSet `json:"access_tokens,omitempty"`
	// Basin names allowed.
	Basins *ResourceSet `json:"basins,omitempty"`
	// Access permissions at operation group level.
	OpGroups *PermittedOperationGroups `json:"op_groups,omitempty"`
	// Operations allowed for the token.
	// A union of allowed operations and groups is used as an effective set of allowed operations.
	Ops []string `json:"ops,omitempty"`
	// Stream names allowed.
	Streams *ResourceSet `json:"streams,omitempty"`
}

// Operations that can be listed in [AccessTokenScope.Ops].
const (
	OperationListBasins          = "list-basins"
	OperationCreateBasin         = "create-basin"
	OperationDeleteBasin         = "delete-basin"
	OperationReconfigureBasin    = "reconfigure-basin"
	OperationGetBasinConfig      = "get-basin-config"
	OperationIssueAccessToken    = "issue-access-token"
	OperationRevokeAccessToken   = "revoke-access-token"
	OperationListAccessTokens    = "list-access-tokens"
	OperationListStreams         = "list-streams"
	OperationCreateStream        = "create-stream"
	OperationDeleteStream        = "delete-stream"
	OperationGetStreamConfig     = "get-stream-config"
	OperationReconfigureStream   = "reconfigure-stream"
	OperationCheckTail           = "check-tail"
	OperationAppend              = "append"
	OperationRead                = "read"
	OperationTrim                = "trim"
	OperationFence               = "fence"
	OperationAccountMetrics      = "account-metrics"
	OperationBasinMetrics        = "basin-metrics"
	OperationStreamMetrics       = "stream-metrics"
	OperationListLocations       = "list-locations"
	OperationGetDefaultLocation  = "get-default-location"
	OperationSetDefaultLocation  = "set-default-location"
	OperationListNetworkPolicies = "list-network-policies"
	OperationCreateNetworkPolicy = "create-network-policy"
	OperationGetNetworkPolicy    = "get-network-policy"
	OperationDeleteNetworkPolicy = "delete-network-policy"
)

// Resources an access token may use: one exact name, or every name with a
// prefix. Exactly one kind applies.
type ResourceSet struct {
	// Match only the resource with this exact name.
	// Use an empty string to match no resources.
	Exact *string `json:"exact,omitempty"`
	// Match all resources that start with this prefix.
	// Use an empty string to match all resource.
	Prefix *string `json:"prefix,omitempty"`
	// Wire tag of a kind this SDK version does not recognize, if any. No other
	// field is set then. Sending a value with Unknown set fails with a
	// [ValidationError].
	Unknown string `json:"-"`
}

// Access permissions at operation group level.
type PermittedOperationGroups struct {
	// Account-level access permissions.
	Account *ReadWritePermissions `json:"account,omitempty"`
	// Basin-level access permissions.
	Basin *ReadWritePermissions `json:"basin,omitempty"`
	// Stream-level access permissions.
	Stream *ReadWritePermissions `json:"stream,omitempty"`
}

// Read and write permissions.
type ReadWritePermissions struct {
	// Read permission.
	Read bool `json:"read,omitempty"`
	// Write permission.
	Write bool `json:"write,omitempty"`
}

// Information about a basin.
type BasinInfo struct {
	// Basin name.
	Name BasinName `json:"name"`
	// Basin location.
	Location *LocationName `json:"location,omitempty"`
	// Creation time.
	CreatedAt time.Time `json:"created_at"`
	// Deletion time, if the basin is being deleted.
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
}

// LocationInfo describes a service-defined basin placement location.
// Locations determine where newly created basins live; private locations are
// restricted to accounts configured for access.
type LocationInfo struct {
	// Location name.
	Name LocationName `json:"name"`
	// Location represents a private placement, limited by account.
	IsPrivate bool `json:"is_private"`
	// Storage classes available to the account in this location.
	StorageClasses []string `json:"storage_classes,omitempty"`
	// Default storage class for this location.
	DefaultStorageClass *string `json:"default_storage_class,omitempty"`
	// [Private networking](https://s2.dev/docs/platform/private-networking) details for the
	// account in this location, which can differ between accounts.
	// Omitted until the account has a basin in this location, and when the location cannot be
	// reached over a private network.
	PrivateNet *PrivateNet `json:"private_net,omitempty"`
}

// How the account can reach a location over a private network. Exactly one kind applies.
type PrivateNet struct {
	// AWS PrivateLink.
	Aws *AwsPrivateNet `json:"aws,omitempty"`
	// Wire tag of a kind this SDK version does not recognize, if any. No other
	// field is set then.
	Unknown string `json:"-"`
}

// How the account reaches a location over AWS PrivateLink.
type AwsPrivateNet struct {
	// AWS PrivateLink endpoint service name, for creating a VPC endpoint.
	ServiceName string `json:"service_name"`
	// Private DNS name of the endpoint service. With private DNS enabled on the VPC endpoint,
	// it resolves to the endpoint, and can be used as the account endpoint so that account
	// requests also go over PrivateLink.
	PrivateDnsName *string `json:"private_dns_name,omitempty"`
}

// Configuration of a basin.
type BasinConfig struct {
	// Create stream on append if it doesn't exist, using the default stream configuration.
	CreateStreamOnAppend *bool `json:"create_stream_on_append,omitempty"`
	// Create stream on read if it doesn't exist, using the default stream configuration.
	CreateStreamOnRead *bool `json:"create_stream_on_read,omitempty"`
	// Encryption algorithm to apply to newly created streams in the basin.
	// Appends and reads to encrypted streams require a client-supplied encryption key.
	StreamCipher *EncryptionAlgorithm `json:"stream_cipher,omitempty"`
	// Default stream configuration.
	DefaultStreamConfig *StreamConfig `json:"default_stream_config,omitempty"`
}

// Information about a stream.
type StreamInfo struct {
	// Stream name.
	Name StreamName `json:"name"`
	// Creation time.
	CreatedAt time.Time `json:"created_at"`
	// Deletion time, if the stream is being deleted.
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	// Encryption algorithm for this stream, if encryption is enabled.
	Cipher *EncryptionAlgorithm `json:"cipher,omitempty"`
}

// Configuration of a stream.
type StreamConfig struct {
	// Delete-on-empty configuration.
	DeleteOnEmpty *DeleteOnEmptyConfig `json:"delete_on_empty,omitempty"`
	// Retention policy for the stream.
	// If unspecified when a stream is created or ensured, the basin's default stream configuration applies,
	// and if that has none, the default is to retain records for 7 days.
	RetentionPolicy *RetentionPolicy `json:"retention_policy,omitempty"`
	// Storage class for recent writes.
	// Discover available values with [LocationsClient.List].
	StorageClass *string `json:"storage_class,omitempty"`
	// Timestamping behavior.
	Timestamping *TimestampingConfig `json:"timestamping,omitempty"`
}

// When an empty stream is deleted automatically.
type DeleteOnEmptyConfig struct {
	// Minimum age in seconds before an empty stream can be deleted.
	// Set to 0 (default) to disable delete-on-empty (don't delete automatically).
	MinAgeSecs *uint64 `json:"min_age_secs,omitempty"`
}

// How long a stream keeps records. Exactly one kind applies.
type RetentionPolicy struct {
	// Age in seconds for automatic trimming of records older than this threshold.
	// This must be set to a value greater than 0 seconds.
	Age *uint64 `json:"age,omitempty"`
	// Retain records unless explicitly trimmed.
	Infinite *InfiniteRetention `json:"infinite,omitempty"`
	// Wire tag of a kind this SDK version does not recognize, if any. No other
	// field is set then. Sending a value with Unknown set fails with a
	// [ValidationError].
	Unknown string `json:"-"`
}

// Retain records unless explicitly trimmed.
type InfiniteRetention struct{}

// Timestamping behavior.
type TimestampingConfig struct {
	// Timestamping mode for appends that influences how timestamps are handled.
	Mode *TimestampingMode `json:"mode,omitempty"`
	// Allow client-specified timestamps to exceed the arrival time.
	// If this is false or not set, client timestamps will be capped at the arrival time.
	Uncapped *bool `json:"uncapped,omitempty"`
}

// Position of a record in a stream.
type StreamPosition struct {
	// Sequence number assigned by the service.
	SeqNum uint64 `json:"seq_num"`
	// Timestamp, which may be client-specified or assigned by the service.
	// If it is assigned by the service, it will represent milliseconds since Unix epoch.
	Timestamp uint64 `json:"timestamp"`
}

// Changes to a basin's configuration. Nil fields are left unchanged.
type BasinReconfiguration struct {
	// Create a stream on append.
	CreateStreamOnAppend *bool `json:"create_stream_on_append,omitempty"`
	// Set to true to clear create-on-append, restoring the server default.
	// Takes precedence over CreateStreamOnAppend.
	ClearCreateStreamOnAppend bool `json:"-"`
	// Create a stream on read.
	CreateStreamOnRead *bool `json:"create_stream_on_read,omitempty"`
	// Set to true to clear create-on-read, restoring the server default.
	// Takes precedence over CreateStreamOnRead.
	ClearCreateStreamOnRead bool `json:"-"`
	// Override for the existing stream cipher.
	StreamCipher *EncryptionAlgorithm `json:"stream_cipher,omitempty"`
	// Set to true to clear the stream cipher, removing encryption for newly created streams.
	// Takes precedence over StreamCipher.
	ClearStreamCipher bool `json:"-"`
	// Changes to the default stream configuration, which streams created in the basin start from.
	// Only the fields set are changed.
	DefaultStreamConfig *StreamReconfiguration `json:"default_stream_config,omitempty"`
	// Set to true to clear the default stream config.
	// Takes precedence over DefaultStreamConfig.
	ClearDefaultStreamConfig bool `json:"-"`
}

func (r BasinReconfiguration) MarshalJSON() ([]byte, error) {
	m := make(map[string]any)
	switch {
	case r.ClearCreateStreamOnAppend:
		m["create_stream_on_append"] = nil
	case r.CreateStreamOnAppend != nil:
		m["create_stream_on_append"] = *r.CreateStreamOnAppend
	}
	switch {
	case r.ClearCreateStreamOnRead:
		m["create_stream_on_read"] = nil
	case r.CreateStreamOnRead != nil:
		m["create_stream_on_read"] = *r.CreateStreamOnRead
	}
	switch {
	case r.ClearStreamCipher:
		m["stream_cipher"] = nil
	case r.StreamCipher != nil:
		m["stream_cipher"] = *r.StreamCipher
	}
	switch {
	case r.ClearDefaultStreamConfig:
		m["default_stream_config"] = nil
	case r.DefaultStreamConfig != nil:
		m["default_stream_config"] = r.DefaultStreamConfig
	}
	return json.Marshal(m)
}

// Changes to a stream's configuration. Nil fields are left unchanged.
type StreamReconfiguration struct {
	// Delete-on-empty configuration.
	DeleteOnEmpty *DeleteOnEmptyReconfiguration `json:"delete_on_empty,omitempty"`
	// Set to true to clear the delete-on-empty configuration.
	// Takes precedence over DeleteOnEmpty.
	ClearDeleteOnEmpty bool `json:"-"`
	// Retention policy for the stream.
	// If nil, the current retention policy is left unchanged.
	RetentionPolicy *RetentionPolicy `json:"retention_policy,omitempty"`
	// Set to true to clear the retention policy, restoring the default.
	// Takes precedence over RetentionPolicy.
	ClearRetentionPolicy bool `json:"-"`
	// Storage class for recent writes.
	StorageClass *string `json:"storage_class,omitempty"`
	// Set to true to restore the inherited storage class.
	// Takes precedence over StorageClass.
	ClearStorageClass bool `json:"-"`
	// Timestamping behavior.
	Timestamping *TimestampingReconfiguration `json:"timestamping,omitempty"`
	// Set to true to clear the timestamping configuration, restoring the server default.
	// Takes precedence over Timestamping.
	ClearTimestamping bool `json:"-"`
}

func (r StreamReconfiguration) MarshalJSON() ([]byte, error) {
	m := make(map[string]any)
	switch {
	case r.ClearDeleteOnEmpty:
		m["delete_on_empty"] = nil
	case r.DeleteOnEmpty != nil:
		m["delete_on_empty"] = r.DeleteOnEmpty
	}
	switch {
	case r.ClearRetentionPolicy:
		m["retention_policy"] = nil
	case r.RetentionPolicy != nil:
		m["retention_policy"] = r.RetentionPolicy
	}
	switch {
	case r.ClearStorageClass:
		m["storage_class"] = nil
	case r.StorageClass != nil:
		m["storage_class"] = *r.StorageClass
	}
	switch {
	case r.ClearTimestamping:
		m["timestamping"] = nil
	case r.Timestamping != nil:
		m["timestamping"] = r.Timestamping
	}
	return json.Marshal(m)
}

// Changes to the delete-on-empty configuration.
type DeleteOnEmptyReconfiguration struct {
	// Minimum age in seconds before an empty stream can be deleted.
	// Set to 0 to disable delete-on-empty (don't delete automatically).
	MinAgeSecs *uint64 `json:"min_age_secs,omitempty"`
	// Set to true to clear the min_age_secs field, restoring the server default.
	// Takes precedence over MinAgeSecs.
	ClearMinAgeSecs bool `json:"-"`
}

func (r DeleteOnEmptyReconfiguration) MarshalJSON() ([]byte, error) {
	m := make(map[string]any)
	switch {
	case r.ClearMinAgeSecs:
		m["min_age_secs"] = nil
	case r.MinAgeSecs != nil:
		m["min_age_secs"] = *r.MinAgeSecs
	}
	return json.Marshal(m)
}

// Changes to the timestamping configuration.
type TimestampingReconfiguration struct {
	// Timestamping mode for appends that influences how timestamps are handled.
	Mode *TimestampingMode `json:"mode,omitempty"`
	// Set to true to clear the timestamping mode, restoring the server default.
	// Takes precedence over Mode.
	ClearMode bool `json:"-"`
	// Allow client-specified timestamps to exceed the arrival time.
	Uncapped *bool `json:"uncapped,omitempty"`
	// Set to true to clear the uncapped setting, restoring the server default.
	// Takes precedence over Uncapped.
	ClearUncapped bool `json:"-"`
}

func (r TimestampingReconfiguration) MarshalJSON() ([]byte, error) {
	m := make(map[string]any)
	switch {
	case r.ClearMode:
		m["mode"] = nil
	case r.Mode != nil:
		m["mode"] = *r.Mode
	}
	switch {
	case r.ClearUncapped:
		m["uncapped"] = nil
	case r.Uncapped != nil:
		m["uncapped"] = *r.Uncapped
	}
	return json.Marshal(m)
}

// Single named value.
type ScalarMetric struct {
	// Metric name.
	Name string `json:"name"`
	// Unit of the metric.
	Unit MetricUnit `json:"unit"`
	// Metric value.
	Value float64 `json:"value"`
}

// Set of string labels.
type LabelMetric struct {
	// Label name.
	Name string `json:"name"`
	// Label values.
	Values []string `json:"values"`
}

// Named series of points, each an instantaneous value.
type GaugeMetric struct {
	// Timeseries name.
	Name string `json:"name"`
	// Unit of the metric.
	Unit MetricUnit `json:"unit"`
	// Timeseries values, each the value at the instant of its timestamp.
	Values []MetricSample `json:"values"`
}

// Named series of points, each accumulated over an interval.
type AccumulationMetric struct {
	// The interval at which data points are accumulated.
	Interval TimeseriesInterval `json:"interval"`
	// Timeseries name.
	Name string `json:"name"`
	// Unit of the metric.
	Unit MetricUnit `json:"unit"`
	// Timeseries values, each accumulated over the interval starting at its
	// timestamp.
	Values []MetricSample `json:"values"`
}

// MetricSample is a timeseries data point.
type MetricSample struct {
	// When the value was taken, or the start of its interval.
	Timestamp time.Time
	// The value.
	Value float64
}

// MarshalJSON encodes s as the API's [timestamp, value] pair, where the
// timestamp is in whole Unix epoch seconds.
func (s MetricSample) MarshalJSON() ([]byte, error) {
	return json.Marshal([2]any{s.Timestamp.Unix(), s.Value})
}

// UnmarshalJSON decodes the API's [timestamp, value] pair, where the
// timestamp is in whole Unix epoch seconds.
func (s *MetricSample) UnmarshalJSON(data []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil {
		return err
	}
	if len(pair) != 2 {
		return fmt.Errorf("metric sample %s is not a [timestamp, value] pair", data)
	}
	timestamp, err := decodeMetricTimestamp(pair[0])
	if err != nil {
		return err
	}
	var value *float64
	if err := json.Unmarshal(pair[1], &value); err != nil {
		return err
	}
	if value == nil {
		return fmt.Errorf("metric sample %s has no value", data)
	}
	*s = MetricSample{Timestamp: timestamp, Value: *value}
	return nil
}

// decodeMetricTimestamp decodes a metric timestamp in whole Unix epoch
// seconds.
func decodeMetricTimestamp(raw json.RawMessage) (time.Time, error) {
	secs, err := strconv.ParseUint(string(raw), 10, 32)
	if err != nil {
		return time.Time{}, fmt.Errorf("metric timestamp %s is not whole Unix seconds from 0 to %d", raw, uint32(math.MaxUint32))
	}
	return time.Unix(int64(secs), 0).UTC(), nil
}

type recordMetricJSON struct {
	Name      string            `json:"name"`
	Timestamp json.RawMessage   `json:"timestamp"`
	Fields    map[string]string `json:"fields"`
}

// MarshalJSON encodes r with its timestamp in whole Unix epoch seconds, as
// the API does.
func (r RecordMetric) MarshalJSON() ([]byte, error) {
	return json.Marshal(recordMetricJSON{
		Name:      r.Name,
		Timestamp: strconv.AppendInt(nil, r.Timestamp.Unix(), 10),
		Fields:    r.Fields,
	})
}

// UnmarshalJSON decodes r from the API, where its timestamp is in whole Unix
// epoch seconds.
func (r *RecordMetric) UnmarshalJSON(data []byte) error {
	var v recordMetricJSON
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	timestamp, err := decodeMetricTimestamp(v.Timestamp)
	if err != nil {
		return err
	}
	*r = RecordMetric{Name: v.Name, Timestamp: timestamp, Fields: v.Fields}
	return nil
}

// One metric in a metric set. Exactly one kind applies.
type Metric struct {
	// Single named value.
	Scalar *ScalarMetric `json:"scalar,omitempty"`
	// Named series of points, each accumulated over an interval.
	Accumulation *AccumulationMetric `json:"accumulation,omitempty"`
	// Named series of points, each an instantaneous value.
	Gauge *GaugeMetric `json:"gauge,omitempty"`
	// Set of string labels.
	Label *LabelMetric `json:"label,omitempty"`
	// Named set of string attributes observed at a point in time.
	Record *RecordMetric `json:"record,omitempty"`
	// Wire tag of a kind this SDK version does not recognize, if any. No other
	// field is set then.
	Unknown string `json:"-"`
}

// Named set of string attributes observed at a point in time.
type RecordMetric struct {
	// Record name.
	Name string `json:"name"`
	// Timestamp of the record, in whole seconds.
	Timestamp time.Time `json:"timestamp"`
	// Named string attributes of the record.
	Fields map[string]string `json:"fields"`
}

// Metrics returned by [MetricsClient].
type MetricSetResponse struct {
	// Metrics comprising the set.
	Values []Metric `json:"values"`
}

// One page of access tokens.
type ListAccessTokensResponse struct {
	// Matching access tokens.
	AccessTokens []AccessTokenInfo `json:"access_tokens"`
	// Indicates that there are more access tokens that match the criteria.
	HasMore bool `json:"has_more"`
}

// A newly issued access token.
type IssueAccessTokenResponse struct {
	// Created access token.
	AccessToken string `json:"access_token"`
}

// One page of basins.
type ListBasinsResponse struct {
	// Matching basins.
	Basins []BasinInfo `json:"basins"`
	// Indicates that there are more basins that match the criteria.
	HasMore bool `json:"has_more"`
}

// One page of streams.
type ListStreamsResponse struct {
	// Matching streams.
	Streams []StreamInfo `json:"streams"`
	// Indicates that there are more results that match the criteria.
	HasMore bool `json:"has_more"`
}

// Header adds structured information to a record as a name-value pair.
type Header struct {
	// Header name.
	// The name cannot be empty, with the exception of an S2 command record.
	Name []byte
	// Header value.
	Value []byte
}

// Creates a Header from string name and value.
func NewHeader(name, value string) Header {
	return Header{Name: []byte(name), Value: []byte(value)}
}

// A record read from a stream.
type SequencedRecord struct {
	// Body of the record.
	Body []byte
	// Series of name-value pairs for this record.
	Headers []Header
	// Sequence number assigned by the service.
	SeqNum uint64
	// Timestamp for this record.
	Timestamp uint64
}

// Reports whether this record is a command record.
// Command records have exactly one header with an empty name.
func (r SequencedRecord) IsCommandRecord() bool {
	return len(r.Headers) == 1 && len(r.Headers[0].Name) == 0
}

// Records returned by one read.
type ReadBatch struct {
	// Records read, in order. A read session never returns an empty batch. A
	// single Read returns none when no records match before it reaches the
	// tail, or a Bytes or Until limit.
	Records []SequencedRecord `json:"records"`
	// The stream's tail: the sequence number the next record will get, and
	// the last record's timestamp. Set when the read reaches the tail without
	// hitting a Count or Bytes limit, and on some batches of recent records.
	Tail *StreamPosition `json:"tail,omitempty"`
}

// Record to be appended to a stream.
type AppendRecord struct {
	// Timestamp for this record.
	// The service will always ensure monotonicity by adjusting it up if necessary to the maximum observed timestamp.
	// Refer to stream timestamping configuration for the finer semantics around whether a client-specified timestamp is required,
	// and whether it will be capped at the arrival time.
	Timestamp *uint64 `json:"timestamp,omitempty"`
	// Series of name-value pairs for this record.
	Headers []Header `json:"headers,omitempty"`
	// Body of the record.
	Body []byte `json:"body,omitempty"`
}

// A batch of records to append atomically.
type AppendInput struct {
	// Batch of records to append atomically, which must contain at least one record, and no more than 1000.
	// The total size of a batch of records may not exceed 1 MiB of metered bytes.
	Records []AppendRecord `json:"records"`
	// Enforce that the sequence number assigned to the first record matches.
	MatchSeqNum *uint64 `json:"match_seq_num,omitempty"`
	// Enforce a fencing token. A stream's token starts out empty, and a fence
	// command record sets it.
	FencingToken *string `json:"fencing_token,omitempty"`
}

// Acknowledgment of an appended batch.
type AppendAck struct {
	// Sequence number and timestamp of the first record that was appended.
	Start StreamPosition `json:"start"`
	// Sequence number after the last appended record, and that record's
	// timestamp. End.SeqNum minus Start.SeqNum is the number of records
	// appended.
	End StreamPosition `json:"end"`
	// The stream's tail: the sequence number the next record will get, and
	// the last record's timestamp. It can be past End if other appends
	// happened at the same time.
	Tail StreamPosition `json:"tail"`
}

// BatchingOptions configures [Batch], [BatchIter], and [BatchAccumulator].
type BatchingOptions struct {
	// How long a batch from [Batch] waits for more records after its first
	// record arrives. Defaults to 5ms; 0 yields each batch once no more
	// records are waiting. Must not be negative. [BatchIter] and
	// [BatchAccumulator] ignore it, even if it is negative.
	Linger *time.Duration
	// Maximum number of records in a batch. Defaults to 1000; must be 1 to
	// 1000.
	MaxBatchRecords *int
	// Maximum metered bytes in a batch. Defaults to 1 MiB; must be 8 bytes to
	// 1 MiB.
	MaxBatchBytes *uint64
	// Fencing token set on every batch, if any. At most 36 bytes.
	FencingToken *string
	// match_seq_num of the first batch, if any. Each later batch's
	// match_seq_num follows from the records before it.
	MatchSeqNum *uint64
}

// ProducerOptions configures a [Producer] and the append session it opens.
type ProducerOptions struct {
	// How long a batch waits for more records after its first record is
	// accepted. Defaults to 5ms; 0 sends each batch as soon as the Producer
	// can, so records submitted together can share a batch. Must not be
	// negative.
	Linger *time.Duration
	// Maximum number of records in a batch. Defaults to 1000; must be 1 to
	// 1000.
	MaxBatchRecords *int
	// Maximum metered bytes in a batch. Defaults to 1 MiB; must be 8 bytes to
	// 1 MiB.
	MaxBatchBytes *uint64
	// Fencing token set on every batch, if any. At most 36 bytes.
	FencingToken *string
	// match_seq_num of the first batch, if any. Each later batch's
	// match_seq_num follows from the records before it.
	MatchSeqNum *uint64
	// Metered bytes of accepted records, including those still waiting in a
	// batch, that may await acks before Submit waits for capacity. Defaults to
	// 5 MiB; must be at least 1 MiB and at least twice MaxBatchBytes.
	MaxUnackedBytes *uint64
}

// Options for [StreamClient.AppendSession].
type AppendSessionOptions struct {
	// Metered bytes of accepted batches that may await acks before Submit
	// waits for capacity. Defaults to 5 MiB; must be at least 1 MiB.
	MaxUnackedBytes *uint64
}

// Arguments for [AccessTokensClient.List].
type ListAccessTokensArgs struct {
	// Filter to access tokens whose IDs begin with this prefix.
	// It must not contain NUL bytes.
	Prefix string `json:"prefix,omitempty"`
	// Filter to access tokens whose IDs lexicographically start after this string.
	// It must not contain NUL bytes.
	StartAfter string `json:"start_after,omitempty"`
	// Number of results, up to a maximum of 1000.
	Limit *int `json:"limit,omitempty"`
}

// Arguments for [AccessTokensClient.ListAll].
type ListAllAccessTokensArgs struct {
	// Filter to access tokens whose IDs begin with this prefix.
	// It must not contain NUL bytes.
	Prefix string
	// Filter to access tokens whose IDs lexicographically start after this string.
	// It must not contain NUL bytes.
	StartAfter string
}

// Arguments for [AccessTokensClient.Issue].
type IssueAccessTokenArgs struct {
	// Access token ID.
	// It must be unique to the account and between 1 and 96 bytes in length, and must not contain NUL bytes.
	ID AccessTokenID `json:"id"`
	// Access token scope.
	Scope AccessTokenScope `json:"scope"`
	// Namespace streams based on the configured stream-level scope, which must be a prefix.
	// Stream name arguments will be automatically prefixed, and the prefix will be stripped when listing streams.
	AutoPrefixStreams bool `json:"auto_prefix_streams,omitempty"`
	// Expiration time. If not set, the expiration will be set to that of the requestor's token.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Slug or full `<slug>.<nonce>` reference of a network policy to restrict the token by.
	// A slug binds the token to the policy that currently holds it.
	// If the requestor's token is itself restricted, this must be omitted or name the same
	// policy, which the new token inherits.
	NetworkPolicy string `json:"network_policy,omitempty"`
}

// What a token may be used from, per path. At least one of PublicNet and
// PrivateNet must be set.
type NetworkPolicy struct {
	// Governs requests arriving over the public path.
	// When omitted, the token cannot be used over the public path.
	PublicNet *PublicNetPolicy `json:"public_net,omitempty"`
	// Governs requests arriving through a private network.
	// When omitted, the token cannot be used through a private network.
	PrivateNet *PrivateNetPolicy `json:"private_net,omitempty"`
}

// What a token may be used from over the public path. Exactly one kind applies.
type PublicNetPolicy struct {
	// Source addresses that may use the token. Between 1 and 32.
	Cidrs []string `json:"cidrs,omitempty"`
	// Wire tag of a kind this SDK version does not recognize, if any. No other
	// field is set then. Sending a value with Unknown set fails with a
	// [ValidationError].
	Unknown string `json:"-"`
}

// Private networks a token may be used through. Exactly one kind applies.
type PrivateNetPolicy struct {
	// AWS PrivateLink.
	Aws *AwsPrivateNetPolicy `json:"aws,omitempty"`
	// Wire tag of a kind this SDK version does not recognize, if any. No other
	// field is set then. Sending a value with Unknown set fails with a
	// [ValidationError].
	Unknown string `json:"-"`
}

// AWS VPC endpoints an access token may be used through.
type AwsPrivateNetPolicy struct {
	// AWS VPC endpoint IDs through which the token may be used.
	VpceIDs []string `json:"vpce_ids"`
}

// A network policy.
type NetworkPolicyInfo struct {
	// Full reference, `<slug>.<nonce>`, which access tokens are bound to.
	ID string `json:"id"`
	// Slug chosen at creation.
	Slug string `json:"slug"`
	// Creation time.
	CreatedAt time.Time `json:"created_at"`
	// The restriction.
	Policy NetworkPolicy `json:"policy"`
}

// Arguments for [NetworkPoliciesClient.List].
type ListNetworkPoliciesArgs struct {
	// Filter to policies whose slugs begin with this prefix.
	Prefix string `json:"prefix,omitempty"`
	// Filter to policies whose slugs lexicographically start after this string.
	StartAfter string `json:"start_after,omitempty"`
	// Number of results, up to a maximum of 1000.
	Limit *int `json:"limit,omitempty"`
}

// Arguments for [NetworkPoliciesClient.ListAll].
type ListAllNetworkPoliciesArgs struct {
	// Filter to policies whose slugs begin with this prefix.
	Prefix string
	// Filter to policies whose slugs lexicographically start after this string.
	StartAfter string
}

// One page of network policies.
type ListNetworkPoliciesResponse struct {
	// Matching network policies.
	NetworkPolicies []NetworkPolicyInfo `json:"network_policies"`
	// Indicates that there are more network policies that match the criteria.
	HasMore bool `json:"has_more"`
}

// Arguments for [NetworkPoliciesClient.Create].
type CreateNetworkPolicyArgs struct {
	// Slug, unique to the account. Up to 96 characters of letters, digits, `-` and `_`.
	Slug string `json:"slug"`
	// The restriction. Policies are immutable; create a new one to change it.
	Policy NetworkPolicy `json:"policy"`
}

// Arguments for [AccessTokensClient.Revoke].
type RevokeAccessTokenArgs struct {
	// Access token ID.
	ID AccessTokenID `json:"id"`
}

// Arguments for [BasinsClient.List].
type ListBasinsArgs struct {
	// Filter to basins whose names begin with this prefix.
	Prefix string `json:"prefix,omitempty"`
	// Filter to basins whose names lexicographically start after this string.
	StartAfter string `json:"start_after,omitempty"`
	// Number of results, up to a maximum of 1000.
	Limit *int `json:"limit,omitempty"`
}

// Arguments for [BasinsClient.ListAll].
type ListAllBasinsArgs struct {
	// Filter to basins whose names begin with this prefix.
	Prefix string
	// Filter to basins whose names lexicographically start after this string.
	StartAfter string
	// Include basins that are being deleted.
	IncludeDeleted bool
}

// Arguments for [BasinsClient.Create].
type CreateBasinArgs struct {
	// Basin name which must be globally unique.
	// It can be between 8 and 48 bytes in length, and comprise lowercase letters, numbers and hyphens.
	// It cannot begin or end with a hyphen.
	Basin BasinName `json:"basin"`
	// Basin configuration.
	Config *BasinConfig `json:"config,omitempty"`
	// Basin location.
	// If omitted when creating, uses the default location for the account.
	// Use [LocationsClient.List] or [LocationsClient.GetDefault] to discover valid values.
	Location *LocationName `json:"location,omitempty"`
}

// Arguments for [BasinsClient.Reconfigure].
type ReconfigureBasinArgs struct {
	// Basin name.
	Basin BasinName
	// Basin reconfiguration.
	Config BasinReconfiguration
}

// EnsureBasinArgs is input for [BasinsClient.Ensure].
type EnsureBasinArgs struct {
	// Basin name.
	Basin BasinName
	// Desired configuration for the basin.
	// If omitted, the basin is ensured with the default configuration.
	Config *BasinConfig
	// Basin location.
	// If omitted when creating, uses the default location for the account.
	// This cannot be changed.
	Location *LocationName
}

// EnsureBasinResponse is the result of [BasinsClient.Ensure].
type EnsureBasinResponse struct {
	// Provisioning outcome.
	Result ProvisionResult
	// Current basin info.
	Basin BasinInfo
}

// Arguments for [StreamsClient.List].
type ListStreamsArgs struct {
	// Filter to streams whose names begin with this prefix.
	// It must not contain NUL bytes.
	Prefix string `json:"prefix,omitempty"`
	// Filter to streams whose names lexicographically start after this string.
	// It must not contain NUL bytes.
	StartAfter string `json:"start_after,omitempty"`
	// Number of results, up to a maximum of 1000.
	Limit *int `json:"limit,omitempty"`
}

// Arguments for [StreamsClient.ListAll].
type ListAllStreamsArgs struct {
	// Filter to streams whose names begin with this prefix.
	// It must not contain NUL bytes.
	Prefix string
	// Filter to streams whose names lexicographically start after this string.
	// It must not contain NUL bytes.
	StartAfter string
	// Include streams that are being deleted.
	IncludeDeleted bool
}

// Arguments for [StreamsClient.Create].
type CreateStreamArgs struct {
	// Stream name that is unique to the basin.
	// It can be between 1 and 253 bytes in length, and must not contain NUL bytes.
	Stream StreamName `json:"stream"`
	// Stream configuration.
	Config *StreamConfig `json:"config,omitempty"`
}

// Arguments for [StreamsClient.Reconfigure].
type ReconfigureStreamArgs struct {
	// Stream name.
	Stream StreamName
	// Stream reconfiguration.
	Config StreamReconfiguration
}

// EnsureStreamArgs is input for [StreamsClient.Ensure].
type EnsureStreamArgs struct {
	// Stream name.
	Stream StreamName
	// Desired stream configuration before basin defaults are applied.
	// Missing fields are filled from the current basin default stream configuration and then
	// server defaults before comparing or writing. If omitted, the stream is ensured using those
	// defaults.
	Config *StreamConfig
}

// EnsureStreamResponse is the result of [StreamsClient.Ensure].
type EnsureStreamResponse struct {
	// Provisioning outcome.
	Result ProvisionResult
	// Current stream state.
	Stream StreamInfo
}
