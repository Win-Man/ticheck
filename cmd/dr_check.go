/*
 * Created: 2022-09-10 11:48:20
 * Author : Win-Man
 * Email : gang.shen0423@gmail.com
 * -----
 * Last Modified:
 * Modified By:
 * -----
 * Description:
 */

package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Win-Man/ticheck/config"
	"github.com/Win-Man/ticheck/pkg"
	"github.com/Win-Man/ticheck/pkg/logger"
	_ "github.com/go-sql-driver/mysql"
	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

const (
	PDAPI_STORE          = "/pd/api/v1/stores"
	PDAPI_CONFIG         = "/pd/api/v1/config"
	PDAPI_DRSTATUS       = "/pd/api/v1/replication_mode/status"
	PDAPI_PDLEADER       = "/pd/api/v1/leader"
	PDAPI_PDMEMBERS      = "/pd/api/v1/members"
	PDAPI_PLACEMENTRULES = "/pd/api/v1/config/rules"
)

type ConstraintInfo struct {
	ConKey    string
	ConOp     pkg.LabelConstraintOp
	ConValues []string
	ConRole   pkg.PeerRoleType
}

func newDRCheckCmd() *cobra.Command {

	cmd := &cobra.Command{
		Use:   "dr-check",
		Short: "dr-check",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.InitDRCheckConfig(configPath)
			if err != nil {
				return err
			}
			logger.InitLogger(logLevel, logPath, cfg.Log)
			log.Info("Welcome to dr-check")
			log.Debugf("Flags:%+v", cmd.Flags())
			log.Debugf("arguments:%s", strings.Join(args, ","))

			return executeDRCheck(cfg)
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "C", "", "config file path")
	cmd.Flags().StringVarP(&logLevel, "log-level", "L", "", "log level: info, debug, warn, error, fatal")
	cmd.Flags().StringVar(&logPath, "log-path", "", "The path of log file")

	return cmd
}

func executeDRCheck(cfg config.DRCheckConfig) error {
	pdAddr := cfg.DRCfg.PDAddr

	// get location labels info
	cfgInfo := pkg.Config{}
	if err := pdGetJSON(pdAddr, PDAPI_CONFIG, &cfgInfo); err != nil {
		return fmt.Errorf("read PD config: %w", err)
	}
	log.Debugf("Get config:%v", cfgInfo)

	// get placement rules
	// The rules only feed the Role column of the store table, so a cluster that
	// does not expose them still gets a full report: PD answers 412 on this
	// endpoint whenever enable-placement-rules is false.
	rulesInfo, err := fetchPlacementRules(pdAddr)
	switch {
	case errors.Is(err, errPlacementDisabled):
		warnf("PD has placement rules disabled (enable-placement-rules = false), " +
			"so the Role column stays empty. dr-auto-sync needs placement rules to " +
			"pin primary and DR replicas to their data centers.")
	case err != nil:
		warnf("cannot read placement rules (%v), the Role column stays empty", err)
	default:
		log.Debugf("Get placement rules:%v", rulesInfo)
	}

	// prepare table header
	extraHeader := []string{"Instance", "Role", "Region_count", "Leader_count"}
	var drInfoTable = table.Table{}
	locationLabels := cfgInfo.Replication.LocationLabels
	if len(locationLabels) == 0 {
		// dr-auto-sync cannot tell the two data centers apart without
		// location-labels, and the table loses its zone columns. Report it
		// instead of silently printing a label-less table.
		warnf("[replication].location-labels is empty in the PD config. " +
			"dr-auto-sync needs it (usually \"zone,host\") to group stores by data " +
			"center, so the store table below has no label columns.")
	}
	header := table.Row{}
	for _, val := range locationLabels {
		header = append(header, val)
	}
	for _, val := range extraHeader {
		header = append(header, val)
	}
	drInfoTable.AppendHeader(header)

	// prepare table rows

	// get stores info
	storeInfo := pkg.StoresInfo{}
	if err := pdGetJSON(pdAddr, PDAPI_STORE, &storeInfo); err != nil {
		return fmt.Errorf("read PD stores: %w", err)
	}
	log.Debugf("Get stores info:%v", storeInfo)
	storeRows := buildStoreRows(storeInfo.Stores, locationLabels, rulesInfo)

	drInfoTable.AppendRows(storeRows)
	// merge cell and set stype
	var colConfigs []table.ColumnConfig
	for idx := 0; idx < len(locationLabels); idx++ {
		colConfigs = append(colConfigs, table.ColumnConfig{
			//Name:      strings.ToUpper(locationLabels[0]),
			Number:    idx + 1,
			AutoMerge: true,
			Align:     text.AlignCenter,
			VAlign:    text.VAlignMiddle,
		})
	}
	drInfoTable.SetColumnConfigs(colConfigs)
	drInfoTable.Style().Options.SeparateRows = true

	// check replication mode
	replicationMode := cfgInfo.ReplicationMode.ReplicationMode
	labelKey := cfgInfo.ReplicationMode.DRAutoSync.LabelKey
	primary := cfgInfo.ReplicationMode.DRAutoSync.Primary
	waitStoreTimeout := cfgInfo.ReplicationMode.DRAutoSync.WaitStoreTimeout
	// Render to stdout: the builtin println writes to stderr, which made the
	// report disappear from any log or pipeline that only captured stdout.
	fmt.Println(drInfoTable.Render())
	fmt.Printf("TiDB Cluster replication mode is [%s]\n", replicationMode)

	drstate, err := getDRState(pdAddr)
	if err != nil {
		warnf("cannot read replication status: %v", err)
	}
	fmt.Printf("DR_AUTO_SYNC State is [%s]\n", drstate)

	if replicationMode == "dr-auto-sync" {
		fmt.Printf("Primary label is [%s = %s]\n", labelKey, primary)
	} else {
		fmt.Printf("NOTE: replication mode is [%s], not [dr-auto-sync], so the "+
			"dr-auto-sync settings reported below are not in use.\n", replicationMode)
	}

	members, err := getPDMembers(pdAddr)
	if err != nil {
		warnf("cannot read PD members: %v", err)
	}
	fmt.Printf("PD member info :\n%s\n", strings.Join(members, "\n"))

	fmt.Printf("Configs info:\nwait-store-timeout = %v\n", waitStoreTimeout)

	return nil
}

// pdHTTPTimeout bounds every PD API call. The previous code used http.Get, which
// has no timeout at all, so a PD that accepts the connection but never answers
// hung the whole check forever.
const pdHTTPTimeout = 10 * time.Second

var pdHTTPClient = &http.Client{Timeout: pdHTTPTimeout}

// errPlacementDisabled is what PD answers when enable-placement-rules is false:
// GET /config/rules returns HTTP 412 with "placement rules feature is disabled".
// The Role column cannot be derived then, but the rest of the report is valid.
var errPlacementDisabled = errors.New("placement rules feature is disabled")

// pdStatusError is a PD API answer whose status code the caller did not expect.
// The body is kept because PD puts the actual reason in it.
type pdStatusError struct {
	Path   string
	Code   int
	Reason string
}

func (e *pdStatusError) Error() string {
	msg := fmt.Sprintf("GET %s returned HTTP %d", e.Path, e.Code)
	if e.Reason != "" {
		msg += " (" + e.Reason + ")"
	}
	return msg
}

// warnf reports a non fatal problem on stderr as well as in the log file: the
// log file is usually not being watched when the tool runs interactively, and
// the log location depends on the config, so stderr is the only place a user
// reliably sees a degraded result.
func warnf(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	log.Warn(msg)
	fmt.Fprintln(os.Stderr, "WARNING: "+msg)
}

// pdGet issues a GET against the PD HTTP API. A non-200 status is not an error
// here: the body is returned so the caller can decide what the status means.
func pdGet(pdAddr, path string) (body []byte, status int, err error) {
	url := "http://" + pdAddr + path
	resp, err := pdHTTPClient.Get(url)
	if err != nil {
		return nil, 0, fmt.Errorf("GET %s failed: %w", url, err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read %s response failed: %w", url, err)
	}
	return body, resp.StatusCode, nil
}

// pdGetJSON GETs path and decodes a 200 answer into out.
func pdGetJSON(pdAddr, path string, out any) error {
	body, status, err := pdGet(pdAddr, path)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return &pdStatusError{Path: path, Code: status, Reason: pdReason(body)}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode %s response failed: %w", path, err)
	}
	return nil
}

// pdReason turns a PD error body into one readable line. PD answers errors with
// either a bare JSON string ("placement rules feature is disabled") or an
// object, so the raw body is kept as the fallback.
func pdReason(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return ""
	}
	var quoted string
	if err := json.Unmarshal([]byte(text), &quoted); err == nil {
		text = quoted
	}
	text = strings.TrimSpace(text)
	if idx := strings.IndexAny(text, "\r\n"); idx >= 0 {
		text = text[:idx]
	}
	if len(text) > 200 {
		text = text[:200] + "..."
	}
	return text
}

// fetchPlacementRules reads the placement rules that carry the dr-auto-sync
// primary / DR roles. errPlacementDisabled is returned verbatim so the caller can
// tell "feature switched off" apart from "could not reach it".
func fetchPlacementRules(pdAddr string) ([]pkg.Rule, error) {
	var rules []pkg.Rule
	if err := pdGetJSON(pdAddr, PDAPI_PLACEMENTRULES, &rules); err != nil {
		var statusErr *pdStatusError
		if errors.As(err, &statusErr) && statusErr.Code == http.StatusPreconditionFailed {
			return nil, errPlacementDisabled
		}
		return nil, err
	}
	return rules, nil
}

// getDRState returns the dr-auto-sync runtime state (sync, sync-recover, async).
func getDRState(pdaddr string) (string, error) {
	statusInfo := pkg.HTTPReplicationStatus{}
	if err := pdGetJSON(pdaddr, PDAPI_DRSTATUS, &statusInfo); err != nil {
		return "", err
	}
	log.Debugf("Get status:%v", statusInfo)
	return statusInfo.DrAutoSync.State, nil
}

// getPDMembers lists the PD members, marking the current leader. A PD cluster in
// the middle of an election reports no leader, and client-urls can be empty for a
// member that has not started serving yet; neither should crash the check.
func getPDMembers(pdaddr string) ([]string, error) {
	membersInfo := pkg.GetMembersResponse{}
	if err := pdGetJSON(pdaddr, PDAPI_PDMEMBERS, &membersInfo); err != nil {
		return nil, err
	}
	log.Debugf("Get pd members info:%v", membersInfo)

	var pdleader string
	if membersInfo.Leader != nil && len(membersInfo.Leader.ClientUrls) > 0 {
		pdleader = membersInfo.Leader.ClientUrls[0]
	}
	var memberUrls []string
	for _, m := range membersInfo.Members {
		if m == nil || len(m.ClientUrls) == 0 {
			log.Warn("Skip pd member without client-urls")
			continue
		}
		url := m.ClientUrls[0]
		memurl := fmt.Sprintf("%s(priority:%3d)", url, m.LeaderPriority)
		if strings.EqualFold(url, pdleader) {
			memurl += " | Leader"
		}
		memberUrls = append(memberUrls, memurl)
	}

	sort.Strings(memberUrls)
	return memberUrls, nil
}

// storeLabelMap expands a store's labels into a lookup map. Every configured
// location label is pre-filled with an empty value, so a store missing that
// label still renders an empty cell instead of shifting the columns.
func storeLabelMap(store *pkg.StoreInfo, locationLabels []string) map[string]string {
	mmap := make(map[string]string, len(locationLabels))
	for _, val := range locationLabels {
		mmap[val] = ""
	}
	if store == nil || store.Store == nil {
		return mmap
	}
	for _, lab := range store.Store.Labels {
		if lab == nil {
			continue
		}
		mmap[lab.Key] = lab.Value
	}
	return mmap
}

// matchStoreRole returns the role of the last placement rule matching the
// store. Several rules can match the same store; PD applies them by rule index
// while this keeps the historical "last match wins" behaviour.
// TODO: switch to "smallest (group, index) wins" after verifying the output
// against a real dr-auto-sync cluster.
func matchStoreRole(store *pkg.StoreInfo, rules []pkg.Rule) pkg.PeerRoleType {
	var role pkg.PeerRoleType
	if store == nil || store.Store == nil {
		return role
	}
	for _, rule := range rules {
		for _, constraint := range rule.LabelConstraints {
			if constraint.MatchStore(store) {
				role = rule.Role
			}
		}
	}
	return role
}

// buildStoreRow renders one table row: the location label columns first, then
// instance, role, region count and leader count. The number of leading label
// columns always follows locationLabels and is never hard coded.
func buildStoreRow(store *pkg.StoreInfo, locationLabels []string, role pkg.PeerRoleType) table.Row {
	mmap := storeLabelMap(store, locationLabels)

	row := make(table.Row, 0, len(locationLabels)+4)
	for _, val := range locationLabels {
		row = append(row, mmap[val])
	}

	var (
		address     string
		regionCount int
		leaderCount int
	)
	if store != nil && store.Store != nil {
		address = store.Store.Address
	}
	if store != nil && store.Status != nil {
		regionCount = store.Status.RegionCount
		leaderCount = store.Status.LeaderCount
	}

	return append(row, address, role, regionCount, leaderCount)
}

// sortRowsByLabels sorts rows by the leading location label columns with a
// stable sort, so stores stay grouped by location in the rendered table.
// Every label column takes part in the comparison, including the first one, and
// the column count follows the cluster's actual location-labels.
// Comparison goes through fmt.Sprint on purpose: a row mixes string,
// pkg.PeerRoleType and int values, and the previous implementation asserted the
// compared column to string, which panicked as soon as a location label column
// was absent (index 1 then lands on the Role column).
func sortRowsByLabels(rows []table.Row, labelCount int) {
	sort.SliceStable(rows, func(i, j int) bool {
		n := labelCount
		if n > len(rows[i]) {
			n = len(rows[i])
		}
		if n > len(rows[j]) {
			n = len(rows[j])
		}
		for k := 0; k < n; k++ {
			av, bv := fmt.Sprint(rows[i][k]), fmt.Sprint(rows[j][k])
			if av != bv {
				return av < bv
			}
		}
		return false
	})
}

// buildStoreRows renders and sorts every store row, skipping TiFlash nodes
// because dr-auto-sync only tracks TiKV replicas.
func buildStoreRows(stores []*pkg.StoreInfo, locationLabels []string, rules []pkg.Rule) []table.Row {
	rows := make([]table.Row, 0, len(stores))
	for _, store := range stores {
		if store == nil || store.Store == nil {
			continue
		}
		mmap := storeLabelMap(store, locationLabels)
		if mmap["engine"] == "tiflash" {
			log.Debug(fmt.Sprintf("Skip tiflash store:%s", store.Store.Address))
			continue
		}
		log.Debug(fmt.Sprintf("Get store infomation:%s", store.Store.Address))
		log.Debug(fmt.Sprintf("store label info:%v", mmap))
		rows = append(rows, buildStoreRow(store, locationLabels, matchStoreRole(store, rules)))
	}
	sortRowsByLabels(rows, len(locationLabels))
	return rows
}
