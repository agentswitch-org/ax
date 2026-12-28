package axql

import (
	"slices"
	"strconv"
	"strings"
)

type entitySchema struct {
	spec               EntitySpec
	fieldIndex         map[string]int
	pkIndices          []int
	tieBreakIndices    []int
	tieBreakNames      []string
	transcriptField    []bool
	requiresTranscript bool
	hasSessionOwner    bool
	idFieldIdx         int

	sessionIDFieldIdx int

	statusFieldIdx   int
	descFieldIdx     int
	locationFieldIdx int
}

type schemaRegistry struct {
	catalog    CatalogSchema
	entities   map[string]*entitySchema
	localPanes *entitySchema // picker-local opt-in only; omitted from catalog and entities
	functions  map[string]FunctionSpec
}

var builtinRegistry = buildRegistry()

func buildRegistry() *schemaRegistry {
	sessions := EntitySpec{
		Name:        EntitySessions,
		ReadOnly:    false,
		PrimaryKey:  []string{SessionFieldID},
		Description: "AgentSwitch sessions visible to the caller.",
		Fields: []FieldSpec{
			{Name: SessionFieldID, Type: TypeString, Nullable: false, Indexed: true, Description: "Canonical Session ID (id locally, host/id on a peer)."},
			{Name: SessionFieldDescription, Type: TypeString, Nullable: true, Indexed: false, Description: "Effective display description (name if set, otherwise title)."},
			{Name: SessionFieldLocation, Type: TypeString, Nullable: true, Indexed: true, Updatable: true, Description: "Concrete Location display path or locator; UPDATE accepts a live parent Location name."},
			{Name: SessionFieldStatus, Type: TypeString, Nullable: false, Indexed: true, Updatable: true, AllowedSet: []string{StatusArchived, StatusClosed}, Description: "Effective session status; UPDATE allows setting 'archived' or 'closed'."},
			{Name: SessionFieldUpdatedTimestamp, Type: TypeTimestamp, Nullable: true, Indexed: false, Description: "Last conversation or activity timestamp (UTC)."},
			{Name: SessionFieldHarness, Type: TypeString, Nullable: true, Indexed: true, Description: "Agent harness name (claude, codex, pi, omp, opencode, grok, agy, etc.)."},
			{Name: SessionFieldHost, Type: TypeString, Nullable: true, Indexed: true, Description: "Host name (empty or null for local, peer name for remote)."},

			{Name: SessionFieldName, Type: TypeString, Nullable: true, Indexed: false, Updatable: true, Description: "User-assigned session name."},
			{Name: SessionFieldTitle, Type: TypeString, Nullable: true, Indexed: false, Description: "Transcript title or latest turn summary."},
			{Name: SessionFieldState, Type: TypeString, Nullable: true, Indexed: true, Description: "Process state (live, crash, idle)."},
			{Name: SessionFieldLifecycle, Type: TypeString, Nullable: true, Indexed: true, Description: "Lifecycle phase (live, concluded, crashed, dormant)."},
			{Name: SessionFieldActivity, Type: TypeString, Nullable: true, Indexed: true, Description: "Runtime activity (working, idle)."},
			{Name: SessionFieldDisplayPhase, Type: TypeString, Nullable: true, Indexed: true, Description: "Merged display phase (live-working, live-waiting, live-done-resident, concluded, crashed, dormant)."},
			{Name: SessionFieldWaiting, Type: TypeString, Nullable: true, Indexed: true, Description: "Waiting reason (input, auth, done)."},
			{Name: SessionFieldStore, Type: TypeString, Nullable: true, Indexed: true, Description: "Harness store or profile name."},
			{Name: SessionFieldModel, Type: TypeString, Nullable: true, Indexed: true, Description: "Model identifier."},
			{Name: SessionFieldModelProvider, Type: TypeString, Nullable: true, Indexed: true, Description: "Model provider name."},
			{Name: SessionFieldEffort, Type: TypeString, Nullable: true, Indexed: true, Description: "Reasoning effort level."},
			{Name: SessionFieldDir, Type: TypeString, Nullable: true, Indexed: true, Description: "Session working directory path."},
			{Name: SessionFieldDirExists, Type: TypeBool, Nullable: true, Indexed: true, Description: "Whether the working directory currently exists."},
			{Name: SessionFieldGroup, Type: TypeString, Nullable: true, Indexed: true, Updatable: true, Description: "Run or group name."},
			{Name: SessionFieldParentID, Type: TypeString, Nullable: true, Indexed: true, Description: "Native subagent parent matching sessions.id."},
			{Name: SessionFieldSubagent, Type: TypeBool, Nullable: true, Indexed: true, Description: "Native harness subagent flag; picker delegation labels are separate."},
			{Name: SessionFieldMode, Type: TypeString, Nullable: true, Indexed: true, Description: "Session mode."},
			{Name: SessionFieldProject, Type: TypeString, Nullable: true, Indexed: true, Description: "Project label value (from project=NAME label)."},
			{Name: SessionFieldLabels, Type: TypeString, Nullable: true, Indexed: false, Updatable: true, Description: "Space-separated labels attached to the session."},
			{Name: SessionFieldLocationID, Type: TypeString, Nullable: true, Indexed: true, Description: "Representative concrete Location ID; matches locations.id and inventory axql_key, not an action address."},
			{Name: SessionFieldPreferredLocationID, Type: TypeString, Nullable: true, Indexed: true, Description: "Preferred live concrete Location ID; matches locations.id and inventory axql_key."},
			{Name: SessionFieldMux, Type: TypeString, Nullable: true, Indexed: true, Description: "Client type (tmux, rex, herdr, zellij, tern)."},
			{Name: SessionFieldLive, Type: TypeBool, Nullable: true, Indexed: true, Description: "Whether the session currently has a live process."},
			{Name: SessionFieldArchived, Type: TypeBool, Nullable: true, Indexed: true, Updatable: true, Description: "Whether the session is archived."},
			{Name: SessionFieldManaged, Type: TypeBool, Nullable: true, Indexed: true, Description: "Whether owned by an AgentSwitch managed supervisor."},
			{Name: SessionFieldManagedRunID, Type: TypeString, Nullable: true, Indexed: true, Description: "Active managed supervisor run generation ID."},
			{Name: SessionFieldObservedOnly, Type: TypeBool, Nullable: true, Indexed: true, Description: "Display-only observation without direct control."},
			{Name: SessionFieldNonAgent, Type: TypeBool, Nullable: true, Indexed: true, Description: "Always false in AXQL; the sessions table excludes non-agent panes."},
			{Name: SessionFieldUnread, Type: TypeBool, Nullable: true, Indexed: true, Description: "Unread attention indicator."},
			{Name: SessionFieldYolo, Type: TypeBool, Nullable: true, Indexed: true, Description: "Permission bypass mode active."},
			{Name: SessionFieldDone, Type: TypeBool, Nullable: true, Indexed: true, Description: "Concluded done flag."},
			{Name: SessionFieldFailed, Type: TypeBool, Nullable: true, Indexed: true, Description: "Concluded failed flag."},
			{Name: SessionFieldDetached, Type: TypeBool, Nullable: true, Indexed: true, Description: "Live session without an attached viewer Location."},
			{Name: SessionFieldCreatedTimestamp, Type: TypeTimestamp, Nullable: true, Indexed: false, Description: "Session creation timestamp (UTC)."},
			{Name: SessionFieldLastOpenedTimestamp, Type: TypeTimestamp, Nullable: true, Indexed: false, Description: "Last opened timestamp in AgentSwitch (UTC)."},
			{Name: SessionFieldArchivedTimestamp, Type: TypeTimestamp, Nullable: true, Indexed: false, Description: "Timestamp when the session was archived (UTC)."},
			{Name: SessionFieldInTokens, Type: TypeInt, Nullable: true, Indexed: false, Description: "Input token count."},
			{Name: SessionFieldOutTokens, Type: TypeInt, Nullable: true, Indexed: false, Description: "Output token count."},
			{Name: SessionFieldContextTokens, Type: TypeInt, Nullable: true, Indexed: false, Description: "Context window tokens used."},
			{Name: SessionFieldContextWindow, Type: TypeInt, Nullable: true, Indexed: false, Description: "Context window token capacity."},
			{Name: SessionFieldContextPct, Type: TypeInt, Nullable: true, Indexed: false, Description: "Context window utilization percentage (0-100)."},
		},
	}

	locations := EntitySpec{
		Name:        EntityLocations,
		ReadOnly:    false,
		PrimaryKey:  []string{LocationFieldID},
		Description: "AgentSwitch Locations (parent containers and concrete Locations).",
		Fields: []FieldSpec{
			{Name: LocationFieldID, Type: TypeString, Nullable: false, Indexed: true, Description: "Opaque Location ID matching inventory axql_key, not an action address."},
			{Name: LocationFieldPath, Type: TypeString, Nullable: true, Indexed: true, Description: "Location display path (e.g. space / tab)."},
			{Name: LocationFieldName, Type: TypeString, Nullable: true, Indexed: true, Description: "Display name of the Location."},
			{Name: LocationFieldMux, Type: TypeString, Nullable: true, Indexed: true, Description: "Client type (tmux, rex, herdr, zellij, tern)."},
			{Name: LocationFieldHost, Type: TypeString, Nullable: true, Indexed: true, Description: "Host name (empty or null for local, peer name for remote)."},
			{Name: LocationFieldLive, Type: TypeBool, Nullable: true, Indexed: true, Description: "Whether the Location is currently live (false for closed history)."},
			{Name: LocationFieldKind, Type: TypeString, Nullable: false, Indexed: true, Description: "Location kind: 'parent' or 'concrete'."},
			{Name: LocationFieldParentLocationID, Type: TypeString, Nullable: true, Indexed: true, Description: "Parent Location ID matching locations.id."},
			{Name: LocationFieldInstance, Type: TypeString, Nullable: true, Indexed: true, Description: "Client instance or socket identifier."},
			{Name: LocationFieldParentID, Type: TypeString, Nullable: true, Indexed: true, Description: "Native parent ID (tmux session ID, space ID)."},
			{Name: LocationFieldParent, Type: TypeString, Nullable: true, Indexed: true, Description: "Native parent name."},
			{Name: LocationFieldWindowID, Type: TypeString, Nullable: true, Indexed: true, Description: "Native child window or tab ID."},
			{Name: LocationFieldWindow, Type: TypeString, Nullable: true, Indexed: true, Description: "Native child window or tab name."},
			{Name: LocationFieldRemote, Type: TypeBool, Nullable: true, Indexed: true, Description: "Whether the Location belongs to a remote peer."},
			{Name: LocationFieldOrigin, Type: TypeBool, Nullable: true, Indexed: true, Description: "Whether this Location is the origin of the current view."},
			{Name: LocationFieldShellOnly, Type: TypeBool, Nullable: true, Indexed: true, Description: "A live concrete Location with only shell panes and no attached agent."},
			{Name: LocationFieldPaneCount, Type: TypeInt, Nullable: true, Indexed: false, Description: "Number of panes observed in the concrete Location."},
			{Name: LocationFieldWindowIndex, Type: TypeInt, Nullable: true, Indexed: false, Description: "Native window or tab index."},
			{Name: LocationFieldSessionCount, Type: TypeInt, Nullable: true, Indexed: false, Description: "Distinct live Sessions here, or remembered Sessions for a closed Location."},
			{Name: LocationFieldDirs, Type: TypeString, Nullable: true, Indexed: false, Description: "Space-separated directories associated with the Location."},
			{Name: LocationFieldUpdatedTimestamp, Type: TypeTimestamp, Nullable: true, Indexed: false, Description: "Last seen timestamp (UTC)."},
		},
	}

	hosts := EntitySpec{
		Name: EntityHosts, ReadOnly: true, PrimaryKey: []string{HostFieldID},
		Description: "Local host, current peers and authorized contact history.",
		Fields: []FieldSpec{
			{Name: HostFieldName, Type: TypeString, Indexed: true, Description: "Logical AX host alias or local."},
			{Name: HostFieldStatus, Type: TypeString, Indexed: true, Description: "local, online, disconnected, never_seen or unverified."},
			{Name: HostFieldFirstSeen, Type: TypeTimestamp, Nullable: true, Description: "First recorded verified contact (UTC)."},
			{Name: HostFieldLastSeen, Type: TypeTimestamp, Nullable: true, Description: "Latest recorded verified contact (UTC)."},
			{Name: HostFieldConfigured, Type: TypeBool, Indexed: true, Description: "In the current host inventory, not just history."},
			{Name: HostFieldID, Type: TypeString, Indexed: true, Description: "Opaque row identity, never a routing address."},
		},
	}

	messages := EntitySpec{
		Name:        EntityMessages,
		ReadOnly:    true,
		PrimaryKey:  []string{MessageFieldID},
		Description: "Read-only transcript messages across authorized Session histories (requires transcript:read).",
		Fields: []FieldSpec{
			{Name: MessageFieldID, Type: TypeString, Nullable: false, Indexed: true, Description: "Opaque unique message ID."},
			{Name: MessageFieldSessionID, Type: TypeString, Nullable: false, Indexed: true, Description: "Owning Session ID matching sessions.id."},

			{Name: MessageFieldHost, Type: TypeString, Nullable: true, Indexed: true, Description: "Host name (null for local, peer name for remote)."},
			{Name: MessageFieldHarness, Type: TypeString, Nullable: false, Indexed: true, Description: "Agent harness name."},
			{Name: MessageFieldSeq, Type: TypeInt, Nullable: false, Indexed: true, Description: "Deterministic message sequence number within the Session."},
			{Name: MessageFieldTimestamp, Type: TypeTimestamp, Nullable: true, Indexed: false, Description: "Message timestamp (UTC), null when unavailable."},
			{Name: MessageFieldRole, Type: TypeString, Nullable: false, Indexed: true, Description: "Message role (user, assistant, etc.)."},
			{Name: MessageFieldContent, Type: TypeString, Nullable: false, Indexed: false, Description: "Normalized message text content."},
			{Name: MessageFieldOrigin, Type: TypeString, Nullable: false, Indexed: true, Description: "Message origin."},
			{Name: MessageFieldSenderSessionID, Type: TypeString, Nullable: true, Indexed: true, Description: "Sender Session ID when sent from another Session."},
		},
	}

	sessionLocations := EntitySpec{
		Name:        EntitySessionLocations,
		ReadOnly:    true,
		PrimaryKey:  []string{SessionLocationFieldID},
		Description: "Read-only verified live attachments between Sessions and concrete Locations (zero rows when detached).",
		Fields: []FieldSpec{
			{Name: SessionLocationFieldID, Type: TypeString, Nullable: false, Indexed: true, Description: "Opaque unique attachment ID."},

			{Name: SessionLocationFieldSessionID, Type: TypeString, Nullable: false, Indexed: true, Description: "Canonical Session ID (id locally, host/id on a peer)."},
			{Name: SessionLocationFieldLocationID, Type: TypeString, Nullable: false, Indexed: true, Description: "Opaque concrete Location ID matching locations.id."},
			{Name: SessionLocationFieldHost, Type: TypeString, Nullable: true, Indexed: true, Description: "Host name (null for local, peer name for remote)."},
			{Name: SessionLocationFieldPreferred, Type: TypeBool, Nullable: false, Indexed: true, Description: "Whether this attachment is the Session's preferred live Location."},
			{Name: SessionLocationFieldRepresentative, Type: TypeBool, Nullable: false, Indexed: true, Description: "Whether this attachment is the Session's representative Location."},
		},
	}

	sessionActivity := EntitySpec{
		Name:        EntitySessionActivity,
		ReadOnly:    true,
		View:        true,
		PrimaryKey:  []string{SessionActivityFieldID},
		Description: "Built-in read-only view of latest transcript user/assistant activity per Session (requires transcript:read).",
		Fields: []FieldSpec{
			{Name: SessionActivityFieldID, Type: TypeString, Nullable: false, Indexed: true, Description: "Session ID matching sessions.id."},

			{Name: SessionActivityFieldName, Type: TypeString, Nullable: true, Indexed: false, Description: "User-assigned session name."},
			{Name: SessionActivityFieldHost, Type: TypeString, Nullable: true, Indexed: true, Description: "Host name (null for local, peer name for remote)."},
			{Name: SessionActivityFieldHarness, Type: TypeString, Nullable: true, Indexed: true, Description: "Agent harness name."},
			{Name: SessionActivityFieldLastUserMessage, Type: TypeString, Nullable: true, Indexed: false, Description: "Newest non-empty user message text from transcript history."},
			{Name: SessionActivityFieldLastUserTimestamp, Type: TypeTimestamp, Nullable: true, Indexed: false, Description: "Timestamp of the newest non-empty user message (UTC)."},
			{Name: SessionActivityFieldLastUserOrigin, Type: TypeString, Nullable: true, Indexed: true, Description: "Origin of the newest non-empty user message."},
			{Name: SessionActivityFieldLastUserSenderSessionID, Type: TypeString, Nullable: true, Indexed: true, Description: "Sender Session ID of the newest non-empty user message when delegated or relayed."},
			{Name: SessionActivityFieldLastAssistantMessage, Type: TypeString, Nullable: true, Indexed: false, Description: "Newest non-empty assistant message text from transcript history."},
			{Name: SessionActivityFieldLastAssistantTimestamp, Type: TypeTimestamp, Nullable: true, Indexed: false, Description: "Timestamp of the newest non-empty assistant message (UTC)."},
		},
	}

	locationOccupancy := EntitySpec{
		Name:        EntityLocationOccupancy,
		ReadOnly:    true,
		View:        true,
		PrimaryKey:  []string{LocationOccupancyFieldID},
		Description: "Built-in read-only view summarizing occupancy and pane counts per Location.",
		Fields: []FieldSpec{
			{Name: LocationOccupancyFieldID, Type: TypeString, Nullable: false, Indexed: true, Description: "Opaque Location ID matching locations.id."},

			{Name: LocationOccupancyFieldHost, Type: TypeString, Nullable: true, Indexed: true, Description: "Host name (null for local, peer name for remote)."},
			{Name: LocationOccupancyFieldMux, Type: TypeString, Nullable: true, Indexed: true, Description: "Client type."},
			{Name: LocationOccupancyFieldPath, Type: TypeString, Nullable: true, Indexed: true, Description: "Location display path."},
			{Name: LocationOccupancyFieldKind, Type: TypeString, Nullable: false, Indexed: true, Description: "Location kind: 'parent' or 'concrete'."},
			{Name: LocationOccupancyFieldLive, Type: TypeBool, Nullable: false, Indexed: true, Description: "Whether the Location is currently live."},
			{Name: LocationOccupancyFieldSessionCount, Type: TypeInt, Nullable: false, Indexed: false, Description: "Count of Sessions associated with this Location."},
			{Name: LocationOccupancyFieldPaneCount, Type: TypeInt, Nullable: true, Indexed: false, Description: "Observed pane count, or NULL when not reported."},
			{Name: LocationOccupancyFieldShellOnly, Type: TypeBool, Nullable: false, Indexed: true, Description: "Whether this is a live concrete Location with only non-agent panes."},
		},
	}

	hostSummary := EntitySpec{
		Name:        EntityHostSummary,
		ReadOnly:    true,
		View:        true,
		PrimaryKey:  []string{HostSummaryFieldID},
		Description: "Built-in read-only view summarizing session and location counts per host.",
		Fields: []FieldSpec{
			{Name: HostSummaryFieldID, Type: TypeString, Nullable: false, Indexed: true, Description: "Opaque host ID matching hosts.id."},

			{Name: HostSummaryFieldName, Type: TypeString, Nullable: false, Indexed: true, Description: "Logical AX host alias or local."},
			{Name: HostSummaryFieldStatus, Type: TypeString, Nullable: false, Indexed: true, Description: "Host status (local, online, disconnected, never_seen, or unverified)."},
			{Name: HostSummaryFieldSessionCount, Type: TypeInt, Nullable: false, Indexed: false, Description: "Total visible Sessions on this host."},
			{Name: HostSummaryFieldLiveSessionCount, Type: TypeInt, Nullable: false, Indexed: false, Description: "Live Sessions on this host."},
			{Name: HostSummaryFieldLocationCount, Type: TypeInt, Nullable: false, Indexed: false, Description: "Visible Locations on this host."},
		},
	}

	functions := []FunctionSpec{
		{Name: "CURRENT_DATETIME", Signature: "CURRENT_DATETIME()", ReturnType: TypeTimestamp, Description: "Returns the pinned execution timestamp in UTC."},
		{Name: "NOW", Signature: "NOW()", ReturnType: TypeTimestamp, Description: "Alias for CURRENT_DATETIME() in UTC."},
		{Name: "CURRENT_DATE", Signature: "CURRENT_DATE()", ReturnType: TypeTimestamp, Description: "Returns UTC midnight (00:00:00Z) of the pinned execution date."},
		{Name: "TIMESTAMP", Signature: "TIMESTAMP(str_or_ts)", ReturnType: TypeTimestamp, Description: "Parses an RFC3339, YYYY-MM-DD HH:MM:SS, or YYYY-MM-DD value into a UTC timestamp."},
		{Name: "DATE", Signature: "DATE(value [, modifier ...])", ReturnType: TypeString, Description: "SQLite calendar date as YYYY-MM-DD text, or NULL. Use TIMESTAMP(DATE(value)) for UTC midnight."},
		{Name: "AGO", Signature: "AGO(duration_or_days)", ReturnType: TypeTimestamp, Description: "Returns CURRENT_DATETIME() minus a duration, duration string ('7d', '12h'), or integer days."},
		{Name: "DATE_ADD", Signature: "DATE_ADD(ts, amount [, unit])", ReturnType: TypeTimestamp, Description: "Adds a duration, integer days, or (n, unit) to a UTC timestamp."},
		{Name: "DATE_SUB", Signature: "DATE_SUB(ts, amount [, unit])", ReturnType: TypeTimestamp, Description: "Subtracts a duration, integer days, or (n, unit) from a UTC timestamp."},
		{Name: "DURATION", Signature: "DURATION(spec)", ReturnType: TypeDuration, Description: "Parses a relative duration literal such as '7d', '12h', '1w2d', or '30m'."},
		{Name: "WEEKS", Signature: "WEEKS(n)", ReturnType: TypeDuration, Description: "Constructs a relative duration of n weeks (7 * 24h each)."},
		{Name: "DAYS", Signature: "DAYS(n)", ReturnType: TypeDuration, Description: "Constructs a relative duration of n days (24h each)."},
		{Name: "HOURS", Signature: "HOURS(n)", ReturnType: TypeDuration, Description: "Constructs a relative duration of n hours."},
		{Name: "MINUTES", Signature: "MINUTES(n)", ReturnType: TypeDuration, Description: "Constructs a relative duration of n minutes."},
		{Name: "SECONDS", Signature: "SECONDS(n)", ReturnType: TypeDuration, Description: "Constructs a relative duration of n seconds."},
		{Name: "LOWER", Signature: "LOWER(s)", ReturnType: TypeString, Description: "SQLite lowercase conversion (ASCII)."},
		{Name: "UPPER", Signature: "UPPER(s)", ReturnType: TypeString, Description: "SQLite uppercase conversion (ASCII)."},
		{Name: "TRIM", Signature: "TRIM(s)", ReturnType: TypeString, Description: "Removes leading and trailing Unicode whitespace."},
		{Name: "LENGTH", Signature: "LENGTH(s)", ReturnType: TypeInt, Description: "Returns the Unicode rune count of a string."},
		{Name: "CONTAINS", Signature: "CONTAINS(s, substr)", ReturnType: TypeBool, Description: "Reports whether s contains substr (case-sensitive)."},
		{Name: "STARTS_WITH", Signature: "STARTS_WITH(s, prefix)", ReturnType: TypeBool, Description: "Reports whether s starts with prefix (case-sensitive)."},
		{Name: "ENDS_WITH", Signature: "ENDS_WITH(s, suffix)", ReturnType: TypeBool, Description: "Reports whether s ends with suffix (case-sensitive)."},
		{Name: "COALESCE", Signature: "COALESCE(a, b, ...)", ReturnType: TypeUnknown, Description: "Returns the first non-NULL argument among compatible types."},
		{Name: "COUNT", Kind: "aggregate", Signature: "COUNT(* | expr)", ReturnType: TypeInt, Description: "Counts rows or non-NULL values in each group."},
		{Name: "MIN", Kind: "aggregate", Signature: "MIN(expr)", ReturnType: TypeUnknown, Description: "Returns the minimum non-NULL value in each group."},
		{Name: "MAX", Kind: "aggregate", Signature: "MAX(expr)", ReturnType: TypeUnknown, Description: "Returns the maximum non-NULL value in each group."},
		{Name: "SUM", Kind: "aggregate", Signature: "SUM(expr)", ReturnType: TypeUnknown, Description: "Returns the sum of non-NULL numeric values in each group."},
		{Name: "AVG", Kind: "aggregate", Signature: "AVG(expr)", ReturnType: TypeFloat, Description: "Returns the floating-point arithmetic mean of non-NULL numeric values in each group."},
		{Name: "MIN_BY", Kind: "aggregate", Signature: "MIN_BY(val, ord)", ReturnType: TypeUnknown, Description: "Returns val from the row minimizing non-NULL ord with deterministic tie-breaking."},
		{Name: "MAX_BY", Kind: "aggregate", Signature: "MAX_BY(val, ord)", ReturnType: TypeUnknown, Description: "Returns val from the row maximizing non-NULL ord with deterministic tie-breaking."},
		{Name: "ROW_NUMBER", Kind: "window", Signature: "ROW_NUMBER() OVER ([PARTITION BY ...] [ORDER BY ...])", ReturnType: TypeInt, Description: "Assigns a deterministic 1-based row number within each window partition."},
	}

	allEntities := []EntitySpec{
		sessions,
		locations,
		hosts,
		messages,
		sessionLocations,
		sessionActivity,
		locationOccupancy,
		hostSummary,
	}

	panes := EntitySpec{
		Name:        EntityPanes,
		ReadOnly:    true,
		PrimaryKey:  []string{PaneFieldID},
		Description: "Picker-local read-only live non-agent panes (no command bodies).",
		Fields: []FieldSpec{

			{Name: PaneFieldID, Type: TypeString, Nullable: false, Indexed: true, Description: "Stable synthetic non-agent pane ID (proc-*)."},
			{Name: PaneFieldProcess, Type: TypeString, Nullable: true, Indexed: true, Description: "Normalized foreground process executable basename (never command arguments)."},
			{Name: PaneFieldShell, Type: TypeBool, Nullable: true, Indexed: true, Description: "Whether the foreground process is an interactive shell."},
			{Name: PaneFieldTitle, Type: TypeString, Nullable: true, Indexed: false, Description: "Sanitized pane display title."},
			{Name: PaneFieldDir, Type: TypeString, Nullable: true, Indexed: true, Description: "Pane working directory path."},
			{Name: PaneFieldDirExists, Type: TypeBool, Nullable: true, Indexed: true, Description: "Whether the working directory currently exists."},
			{Name: PaneFieldHost, Type: TypeString, Nullable: true, Indexed: true, Description: "Host name (null for local)."},
			{Name: PaneFieldMux, Type: TypeString, Nullable: true, Indexed: true, Description: "Client type (tmux, rex, herdr, zellij, tern)."},
			{Name: PaneFieldLocation, Type: TypeString, Nullable: true, Indexed: true, Description: "Concrete Location display path."},
			{Name: PaneFieldLocationID, Type: TypeString, Nullable: true, Indexed: true, Description: "Opaque concrete Location ID matching locations.id."},
			{Name: PaneFieldLive, Type: TypeBool, Nullable: true, Indexed: true, Description: "Whether the pane is live (always true for eligible panes)."},
			{Name: PaneFieldUpdatedTimestamp, Type: TypeTimestamp, Nullable: true, Indexed: false, Description: "Last observed terminal output or status timestamp (UTC)."},
		},
	}

	reg := &schemaRegistry{
		catalog: CatalogSchema{
			Entities:  allEntities,
			Functions: functions,
			LikeSyntax: &LikeSyntaxSpec{
				BareWildcard:      `unquoted patterns containing % or \ after LIKE/ILIKE enable % and _ wildcards with \ escapes (e.g. LIKE %term%)`,
				StandardWildcards: true,
				QuotedLiteral:     `use = for literal text, or escape literal % and _ (e.g. LIKE '\%term\%' ESCAPE '\')`,
				QuotedWildcard:    `SQLite LIKE folds ASCII, ILIKE folds Unicode; both use % and _ wildcards (e.g. LIKE '%two words%'); ESCAPE 'c' sets an escape character`,
				BareEscape:        `\`,
			},
		},
		entities:   make(map[string]*entitySchema, len(allEntities)),
		localPanes: buildEntitySchema(panes),
		functions:  make(map[string]FunctionSpec, len(functions)),
	}

	for _, e := range reg.catalog.Entities {
		reg.entities[e.Name] = buildEntitySchema(e)
	}
	for _, fn := range functions {
		reg.functions[fn.Name] = fn
	}
	return reg
}

func buildEntitySchema(e EntitySpec) *entitySchema {
	reqTranscript := e.Name == EntityMessages || e.Name == EntitySessionActivity
	hasSessionOwner := e.Name == EntitySessions ||
		e.Name == EntityMessages ||
		e.Name == EntitySessionActivity ||
		e.Name == EntitySessionLocations
	es := &entitySchema{
		spec:               e,
		fieldIndex:         make(map[string]int, len(e.Fields)),
		transcriptField:    make([]bool, len(e.Fields)),
		requiresTranscript: reqTranscript,
		hasSessionOwner:    hasSessionOwner,
		idFieldIdx:         -1,

		sessionIDFieldIdx: -1,

		statusFieldIdx:   -1,
		descFieldIdx:     -1,
		locationFieldIdx: -1,
	}
	for i, f := range e.Fields {
		es.fieldIndex[f.Name] = i
		if reqTranscript {
			es.transcriptField[i] = true
		}
		switch f.Name {
		case "id":
			es.idFieldIdx = i
		case "session_id":
			es.sessionIDFieldIdx = i
		case "status":
			es.statusFieldIdx = i
		case "description":
			es.descFieldIdx = i
		case SessionFieldLocation:
			es.locationFieldIdx = i
		}
	}
	for _, pk := range e.PrimaryKey {
		if idx, ok := es.fieldIndex[pk]; ok {
			es.pkIndices = append(es.pkIndices, idx)
		}
	}
	if e.Name == EntityMessages {
		es.tieBreakNames = []string{MessageFieldSessionID, MessageFieldSeq, MessageFieldID}
		for _, tb := range es.tieBreakNames {
			if idx, ok := es.fieldIndex[tb]; ok {
				es.tieBreakIndices = append(es.tieBreakIndices, idx)
			}
		}
	} else {
		es.tieBreakNames = slices.Clone(e.PrimaryKey)
		es.tieBreakIndices = slices.Clone(es.pkIndices)
	}
	return es
}

// HasSessionOwner reports whether an ungrouped result rooted at entity
// identifies one Session per row, independent of the projected columns.
func HasSessionOwner(entity string) bool {
	es := builtinRegistry.entities[entity]
	return es != nil && es.hasSessionOwner
}

// EntityNames returns visible tables and views in catalog order without
// copying the field and function specifications for capability discovery.
func EntityNames(includeTranscripts bool) []string {
	entities := builtinRegistry.catalog.Entities
	names := make([]string, 0, len(entities))
	for _, e := range entities {
		if includeTranscripts || !IsTranscriptEntity(e.Name) {
			names = append(names, e.Name)
		}
	}
	return names
}

func isTranscriptField(entity, field string) bool {
	es := builtinRegistry.entities[canonicalIdent(entity)]
	if es == nil {
		return false
	}
	idx, ok := es.fieldIndex[canonicalIdent(field)]
	if !ok {
		return false
	}
	return es.transcriptField[idx]
}

func cloneEntitySpec(e EntitySpec) EntitySpec {
	ec := e
	ec.PrimaryKey = slices.Clone(e.PrimaryKey)
	ec.Fields = make([]FieldSpec, len(e.Fields))
	for j, f := range e.Fields {
		fc := f
		fc.AllowedSet = slices.Clone(f.AllowedSet)
		ec.Fields[j] = fc
	}
	return ec
}

func cloneSchema() CatalogSchema {
	out := CatalogSchema{
		Entities:  make([]EntitySpec, len(builtinRegistry.catalog.Entities)),
		Functions: slices.Clone(builtinRegistry.catalog.Functions),
	}
	if builtinRegistry.catalog.LikeSyntax != nil {
		ls := *builtinRegistry.catalog.LikeSyntax
		out.LikeSyntax = &ls
	}
	for i, e := range builtinRegistry.catalog.Entities {
		out.Entities[i] = cloneEntitySpec(e)
	}
	return out
}

func resolveLimits(in Limits) Limits {
	d := DefaultLimits()
	if in.MaxQueryBytes > 0 {
		d.MaxQueryBytes = in.MaxQueryBytes
	}
	if in.MaxTokens > 0 {
		d.MaxTokens = in.MaxTokens
	}
	if in.MaxASTDepth > 0 {
		d.MaxASTDepth = in.MaxASTDepth
	}
	if in.MaxExprNodes > 0 {
		d.MaxExprNodes = in.MaxExprNodes
	}
	if in.MaxColumns > 0 {
		d.MaxColumns = in.MaxColumns
	}
	if in.MaxOrderBy > 0 {
		d.MaxOrderBy = in.MaxOrderBy
	}
	if in.MaxInList > 0 {
		d.MaxInList = in.MaxInList
	}
	if in.MaxLikePatternLen > 0 {
		d.MaxLikePatternLen = in.MaxLikePatternLen
	}
	if in.MaxLikeWildcards > 0 {
		d.MaxLikeWildcards = in.MaxLikeWildcards
	}
	if in.MaxLimit > 0 {
		d.MaxLimit = in.MaxLimit
	}
	if in.MaxOffset > 0 {
		d.MaxOffset = in.MaxOffset
	}
	if in.MaxJoins > 0 {
		d.MaxJoins = in.MaxJoins
	}
	if in.MaxGroupBy > 0 {
		d.MaxGroupBy = in.MaxGroupBy
	}
	if in.MaxAggregates > 0 {
		d.MaxAggregates = in.MaxAggregates
	}
	if in.MaxWindows > 0 {
		d.MaxWindows = in.MaxWindows
	}
	return d
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

func singleDiagError(kind DiagnosticKind, code, msg string, span Span, hint string) *Error {
	return &Error{
		Diagnostics: []Diagnostic{{
			Kind:    kind,
			Code:    code,
			Message: msg,
			Span:    span,
			Hint:    hint,
		}},
	}
}

func wrapCauseError(kind DiagnosticKind, code, msg string, span Span, cause error) *Error {
	return &Error{
		Diagnostics: []Diagnostic{{
			Kind:    kind,
			Code:    code,
			Message: msg,
			Span:    span,
		}},
		cause: cause,
	}
}

func canonicalIdent(s string) string {
	return strings.ToLower(s)
}
