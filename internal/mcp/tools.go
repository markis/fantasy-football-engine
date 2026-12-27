package mcp

const (
	// readOnlyHint is the MCP annotation that tells whether a tool changes nothing.
	readOnlyHint = "readOnlyHint"

	schemaTypeObject  = "object"
	schemaProperties  = "properties"
	schemaType        = "type"
	schemaTypeString  = "string"
	schemaTypeInteger = "integer"
	schemaTypeNumber  = "number"
	schemaTypeBoolean = "boolean"
	schemaTypeArray   = "array"
	schemaDescription = "description"
	schemaDefault     = "default"
	schemaEnum        = "enum"
	schemaRequired    = "required"
	schemaItems       = "items"
	schemaMaxItems    = "maxItems"
	schemaMinItems    = "minItems"
	serverName        = "fantasy-football-engine"
	contentTypeJSON   = "application/json"
	statusOK          = "ok"
	toolStatus        = "status"
	toolService       = "service"
	toolsKey          = "tools"
	textType          = "text"
	jsonrpcVersion    = "2.0"
	isErrorKey        = "isError"
	contentKey        = "content"
	paramPosition     = "position"
	paramSuperflex    = "superflex"
	paramLeagueID     = "league_id"
	paramUserID       = "user_id"
	paramUserIDs      = "user_ids"
	paramWeek         = "week"
	paramQuery        = "query"
	paramPlayerID     = "player_id"
	paramPlayerIDs    = "player_ids"
	paramLimit        = "limit"
	paramOffset       = "offset"
	paramEnvelope     = "envelope"
	paramDays         = "days"
	paramRelevantOnly = "relevant_only"

	paramIncludePlayers  = "include_players"
	paramIncludeAllStats = "include_all_stats"
	paramFull            = "full"

	// Sleeper GraphQL tool arguments.
	paramSport      = "sport"
	paramSeason     = "season"
	paramSeasonType = "season_type"
	paramRosterID   = "roster_id"
	paramStatus     = "status"
	paramType       = "type"
	paramOrderBy    = "order_by"
	paramPositions  = "positions"
	paramCategory   = "category"
	paramGameID     = "game_id"
	paramAdds       = "adds"
	paramDrops      = "drops"
	paramConfirm    = "confirm"

	// Sleeper GraphQL defaults.
	sportNFL          = "nfl"
	seasonTypeRegular = "regular"
	statCategory      = "stat"
	statOrderByPtsPPR = "pts_ppr"
	txnTypeFreeAgent  = "free_agent"
	defaultStatRows   = 10
	defaultTxnRows    = 50
	// The REST transaction endpoint returns a whole week; ten rows keeps the
	// tool output near the size of the GraphQL one.
	defaultRestTxnRows = 10
	// A popular player is owned by 150+ managers; the top 20 carry the signal.
	defaultOverlapOwners = 20
	// maxTxnPlayers bounds each list of a transaction; no roster is this large.
	maxTxnPlayers = 100

	// maxLeagueUsers bounds the user_ids of evaluate_league: no fantasy league
	// has more teams than this.
	maxLeagueUsers = 32

	descCurrentSeason  = "Defaults to the current season"
	descCurrentWeek    = "Defaults to the current NFL week. Required with another season or season_type"
	descWeekSeasonType = "pre, regular or post. Defaults to regular; with week omitted, to that of the current week"

	// descPlayerRef goes with an argument for a player, and descUnclearName with a
	// tool that has one.
	descPlayerRef   = "Name or Sleeper player ID, e.g. \"Josh Allen\" or \"4984\""
	descUnclearName = "A name that fits several active players returns them as candidates, the most valuable first."

	descPosition        = "Sleeper position code, e.g. QB, RB, WR, TE, K or DEF"
	descLeagueSuperflex = "Whether the league can start two quarterbacks. Omit it to use the league's own format; " +
		"without a league it is false. Ignored for a league with a configured FantasyCalc market, which decides the format"
	// descValueSource goes with every tool that prices the players of a league.
	descValueSource = "source, format (1QB or superflex) and as_of name the trade values used. "
)
