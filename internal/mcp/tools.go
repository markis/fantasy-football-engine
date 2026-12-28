package mcp

const (
	serverName        = "fantasy-football-engine"
	contentTypeJSON   = "application/json"
	jsonrpcVersion    = "2.0"
	paramSuperflex    = "superflex"
	paramUserID       = "user_id"
	paramUserIDs      = "user_ids"
	paramPlayerIDs    = "player_ids"
	paramLimit        = "limit"
	paramOffset       = "offset"
	paramEnvelope     = "envelope"
	paramDays         = "days"
	paramRelevantOnly = "relevant_only"

	paramIncludePlayers  = "include_players"
	paramIncludeAllStats = "include_all_stats"

	// Sleeper GraphQL tool arguments.
	paramSport      = "sport"
	paramSeasonType = "season_type"
	paramType       = "type"
	paramOrderBy    = "order_by"
	paramCategory   = "category"
	paramAdds       = "adds"
	paramDrops      = "drops"
	paramDrop       = "drop"
	paramWaiverBid  = "waiver_bid"

	paramGive         = "give"
	paramGet          = "get"
	paramAllowOverpay = "allow_overpay"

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

	// descUnclearName goes with a tool that has an argument for a player.
	descUnclearName = "A name that fits several active players returns them as candidates, the most valuable first."

	// descNoValue goes with every tool that shows trade values.
	descNoValue = "A missing trade_value is unknown, not 0. "

	// descValueSource goes with every tool that prices the players of a league.
	descValueSource = "source, format (1QB or superflex) and as_of name the trade values used. " + descNoValue
)
