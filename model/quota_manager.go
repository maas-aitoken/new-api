package model

import (
	"cmp"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// UserQuotaManagerUser makes ManagerId the quota manager of MemberId (QuotaManagerGrant).
type UserQuotaManagerUser struct {
	Id        int   `json:"id"`
	ManagerId int   `json:"manager_id" gorm:"not null;uniqueIndex:idx_user_quota_manager_pair,priority:1"`
	MemberId  int   `json:"member_id" gorm:"not null;uniqueIndex:idx_user_quota_manager_pair,priority:2"`
	CreatedAt int64 `json:"created_at" gorm:"type:bigint;not null"`
	UpdatedBy int   `json:"updated_by" gorm:"not null"`
}

// UserQuotaManagerOrg makes ManagerId the quota manager of a department and those below it.
type UserQuotaManagerOrg struct {
	Id        int    `json:"id"`
	ManagerId int    `json:"manager_id" gorm:"not null;index"`
	OrgPath   string `json:"org_path" gorm:"type:varchar(512);not null"`
	CreatedAt int64  `json:"created_at" gorm:"type:bigint;not null"`
	UpdatedBy int    `json:"updated_by" gorm:"not null"`
}

// UserQuotaPolicy is what a quota manager set for a user; no row is the default (not locked).
type UserQuotaPolicy struct {
	Id     int `json:"-"`
	UserId int `json:"user_id" gorm:"uniqueIndex"`
	// Locked keeps the user at the current quota: no automatic raise, and once it is used up
	// requests stop until the monthly reset or a quota manager changes it.
	Locked    bool  `json:"locked" gorm:"not null"`
	UpdatedBy int   `json:"updated_by" gorm:"not null;default:0"`
	UpdatedAt int64 `json:"updated_at" gorm:"type:bigint;not null;default:0"`
}

// SubscriptionTierLockAlert marks a lock notice sent for the subscription at AmountTotal; it is
// dropped once the subscription has quota again, so the next lock notifies again.
type SubscriptionTierLockAlert struct {
	Id                 int   `json:"id"`
	UserSubscriptionId int   `json:"user_subscription_id" gorm:"uniqueIndex"`
	AmountTotal        int64 `json:"amount_total" gorm:"type:bigint;not null;default:0"`
	CreatedAt          int64 `json:"created_at" gorm:"bigint"`
}

// SubscriptionTierDropNotice is a locked member's tier the monthly reset lowered, kept until the
// member is told; it is written with the drop, so a rolled-back reset leaves none.
type SubscriptionTierDropNotice struct {
	Id                 int   `json:"id"`
	UserId             int   `json:"user_id" gorm:"not null;index"`
	UserSubscriptionId int   `json:"user_subscription_id" gorm:"not null"`
	PlanId             int   `json:"plan_id" gorm:"not null"`
	FromAmount         int64 `json:"from_amount" gorm:"type:bigint;not null"`
	ToAmount           int64 `json:"to_amount" gorm:"type:bigint;not null"`
	LastUsed           int64 `json:"last_used" gorm:"type:bigint;not null"`
	CreatedAt          int64 `json:"created_at" gorm:"type:bigint;not null"`
}

const (
	QuotaManagerSourceUser   = "grant_user" // a person-level quota manager grant
	QuotaManagerSourceOrg    = "grant_org"  // the deepest department grant covering the person
	QuotaManagerSourceLeader = "leader"     // the straight-line manager
	QuotaManagerSourceNone   = "none"       // administrators only
)

type QuotaManagerContact struct {
	Id    int    `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// QuotaManagerResolution is who manages a person's quota: they receive the leader notices and
// may change the tier and policy.
type QuotaManagerResolution struct {
	Managers []QuotaManagerContact `json:"managers"`
	Source   string                `json:"source"`
}

func (r QuotaManagerResolution) Has(userId int) bool {
	return slices.ContainsFunc(r.Managers, func(contact QuotaManagerContact) bool { return contact.Id == userId })
}

type quotaManagerPerson struct {
	Id          int
	Status      int
	Username    string
	DisplayName string
	Email       string
	OrgPath     string
	LeaderEmail string
}

func (p quotaManagerPerson) contact() QuotaManagerContact {
	return QuotaManagerContact{Id: p.Id, Name: cmp.Or(strings.TrimSpace(p.DisplayName), p.Username), Email: p.Email}
}

// quotaManagerGraph holds everything the resolution reads, so a person and its reverse lookup
// always agree.
type quotaManagerGraph struct {
	people     map[int]quotaManagerPerson
	order      []int          // people ids ascending
	byEmail    map[string]int // lowercased email -> oldest account
	userGrants map[int][]int  // member -> managers
	orgGrants  map[string][]int
}

const quotaManagerGraphTTL = 30 * time.Second

var quotaManagerGraphCache struct {
	sync.Mutex
	graph  *quotaManagerGraph
	loaded time.Time
}

// InvalidateQuotaManagerCache drops the cached resolution after grants, users or managers change.
func InvalidateQuotaManagerCache() {
	quotaManagerGraphCache.Lock()
	quotaManagerGraphCache.graph = nil
	quotaManagerGraphCache.Unlock()
}

// cachedQuotaManagerGraph is shared for 30 s; the SSO sync changes managers hourly at most and
// grant saves on this instance drop it.
func cachedQuotaManagerGraph() (*quotaManagerGraph, error) {
	quotaManagerGraphCache.Lock()
	defer quotaManagerGraphCache.Unlock()
	if quotaManagerGraphCache.graph != nil && time.Since(quotaManagerGraphCache.loaded) < quotaManagerGraphTTL {
		return quotaManagerGraphCache.graph, nil
	}
	graph, err := loadQuotaManagerGraph()
	if err != nil {
		return nil, err
	}
	quotaManagerGraphCache.graph = graph
	quotaManagerGraphCache.loaded = time.Now()
	return graph, nil
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func loadQuotaManagerGraph() (*quotaManagerGraph, error) {
	var rows []struct {
		Id                       int
		Status                   int
		Username                 string
		DisplayName              string
		Email                    string
		OrgStr                   string
		StraightLineManagerEmail string
	}
	if err := DB.Model(&User{}).
		Select("id", "status", "username", "display_name", "email", "org_str", "straight_line_manager_email").
		Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	graph := &quotaManagerGraph{
		people:     make(map[int]quotaManagerPerson, len(rows)),
		order:      make([]int, 0, len(rows)),
		byEmail:    make(map[string]int, len(rows)),
		userGrants: make(map[int][]int),
		orgGrants:  make(map[string][]int),
	}
	for _, row := range rows {
		graph.people[row.Id] = quotaManagerPerson{
			Id: row.Id, Status: row.Status, Username: row.Username, DisplayName: row.DisplayName,
			Email: row.Email, OrgPath: normalizeOrgPath(row.OrgStr), LeaderEmail: row.StraightLineManagerEmail,
		}
		graph.order = append(graph.order, row.Id)
		if email := normalizeEmail(row.Email); email != "" {
			if _, taken := graph.byEmail[email]; !taken {
				graph.byEmail[email] = row.Id
			}
		}
	}
	var userGrants []UserQuotaManagerUser
	if err := DB.Order("id").Find(&userGrants).Error; err != nil {
		return nil, err
	}
	for _, grant := range userGrants {
		graph.userGrants[grant.MemberId] = append(graph.userGrants[grant.MemberId], grant.ManagerId)
	}
	var orgGrants []UserQuotaManagerOrg
	if err := DB.Order("id").Find(&orgGrants).Error; err != nil {
		return nil, err
	}
	for _, grant := range orgGrants {
		graph.orgGrants[grant.OrgPath] = append(graph.orgGrants[grant.OrgPath], grant.ManagerId)
	}
	return graph, nil
}

// eligible keeps enabled accounts other than the member that are not excluded.
func (g *quotaManagerGraph) eligible(memberId int, ids []int) []QuotaManagerContact {
	contacts := make([]QuotaManagerContact, 0, len(ids))
	for _, id := range ids {
		person, ok := g.people[id]
		if !ok || id == memberId || person.Status != common.UserStatusEnabled || operation_setting.QuotaManagerExcluded(person.Email) {
			continue
		}
		if !slices.ContainsFunc(contacts, func(contact QuotaManagerContact) bool { return contact.Id == id }) {
			contacts = append(contacts, person.contact())
		}
	}
	slices.SortFunc(contacts, func(a, b QuotaManagerContact) int { return cmp.Compare(a.Id, b.Id) })
	return contacts
}

// resolve takes the first level with an eligible manager: person grants, the deepest department
// grant, then the straight-line manager. A grant replaces the straight-line manager.
func (g *quotaManagerGraph) resolve(memberId int) QuotaManagerResolution {
	member, ok := g.people[memberId]
	if !ok {
		return QuotaManagerResolution{Managers: []QuotaManagerContact{}, Source: QuotaManagerSourceNone}
	}
	if managers := g.eligible(memberId, g.userGrants[memberId]); len(managers) > 0 {
		return QuotaManagerResolution{Managers: managers, Source: QuotaManagerSourceUser}
	}
	if member.OrgPath != "" {
		segments := strings.Split(member.OrgPath, "/")
		for depth := len(segments); depth >= 1; depth-- {
			if managers := g.eligible(memberId, g.orgGrants[strings.Join(segments[:depth], "/")]); len(managers) > 0 {
				return QuotaManagerResolution{Managers: managers, Source: QuotaManagerSourceOrg}
			}
		}
	}
	if leaderId, ok := g.byEmail[normalizeEmail(member.LeaderEmail)]; ok {
		if managers := g.eligible(memberId, []int{leaderId}); len(managers) > 0 {
			return QuotaManagerResolution{Managers: managers, Source: QuotaManagerSourceLeader}
		}
	}
	return QuotaManagerResolution{Managers: []QuotaManagerContact{}, Source: QuotaManagerSourceNone}
}

// ResolveQuotaManagers is who manages the user's quota now.
func ResolveQuotaManagers(userId int) (QuotaManagerResolution, error) {
	graph, err := cachedQuotaManagerGraph()
	if err != nil {
		return QuotaManagerResolution{}, err
	}
	return graph.resolve(userId), nil
}

// ListQuotaManagedMemberIds is everyone whose quota the manager manages, ascending.
func ListQuotaManagedMemberIds(managerId int) ([]int, error) {
	graph, err := cachedQuotaManagerGraph()
	if err != nil {
		return nil, err
	}
	ids := make([]int, 0)
	for _, id := range graph.order {
		if id != managerId && graph.resolve(id).Has(managerId) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// QuotaManagerChange is a person whose quota managers a grant save changes.
type QuotaManagerChange struct {
	UserId      int                   `json:"user_id"`
	Username    string                `json:"username"`
	DisplayName string                `json:"display_name"`
	From        []QuotaManagerContact `json:"from"`
	To          []QuotaManagerContact `json:"to"`
}

// PreviewQuotaManagerGrant lists whose managers change if the manager's quota grant were replaced
// by these people and departments, normalized as Replace stores them.
func PreviewQuotaManagerGrant(managerId int, memberIds []int, orgPaths []string) ([]QuotaManagerChange, error) {
	before, err := loadQuotaManagerGraph()
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(orgPaths))
	for _, orgPath := range orgPaths {
		if path := normalizeOrgPath(orgPath); path != "" {
			paths = append(paths, path)
		}
	}
	outermost := outermostOrgPaths(paths)
	after := &quotaManagerGraph{people: before.people, order: before.order, byEmail: before.byEmail,
		userGrants: make(map[int][]int, len(before.userGrants)), orgGrants: make(map[string][]int, len(before.orgGrants))}
	for memberId, managers := range before.userGrants {
		after.userGrants[memberId] = slices.DeleteFunc(slices.Clone(managers), func(id int) bool { return id == managerId })
	}
	for path, managers := range before.orgGrants {
		after.orgGrants[path] = slices.DeleteFunc(slices.Clone(managers), func(id int) bool { return id == managerId })
	}
	for _, memberId := range memberIds {
		person, ok := before.people[memberId]
		if !ok || memberId == managerId || orgPathCovered(person.OrgPath, outermost) {
			continue
		}
		after.userGrants[memberId] = append(after.userGrants[memberId], managerId)
	}
	for _, path := range outermost {
		after.orgGrants[path] = append(after.orgGrants[path], managerId)
	}
	changes := make([]QuotaManagerChange, 0)
	sameManagers := func(a, b []QuotaManagerContact) bool {
		return slices.EqualFunc(a, b, func(x, y QuotaManagerContact) bool { return x.Id == y.Id })
	}
	for _, id := range before.order {
		from, to := before.resolve(id).Managers, after.resolve(id).Managers
		if sameManagers(from, to) {
			continue
		}
		person := before.people[id]
		changes = append(changes, QuotaManagerChange{UserId: id, Username: person.Username, DisplayName: person.DisplayName, From: from, To: to})
	}
	return changes, nil
}

// outermostOrgPaths drops paths below another one in the list.
func outermostOrgPaths(paths []string) []string {
	sorted := slices.Clone(paths)
	// Shorter paths first, so a department below a granted one is dropped.
	slices.SortStableFunc(sorted, func(a, b string) int { return cmp.Compare(len(a), len(b)) })
	outermost := make([]string, 0, len(sorted))
	for _, path := range sorted {
		if !orgPathCovered(path, outermost) {
			outermost = append(outermost, path)
		}
	}
	return outermost
}

func getUserQuotaPolicyTx(tx *gorm.DB, userId int) (UserQuotaPolicy, error) {
	var policy UserQuotaPolicy
	err := tx.Where("user_id = ?", userId).Limit(1).Find(&policy).Error
	return policy, err
}

// GetUserQuotaPolicy is the zero policy (not locked) for users without one.
func GetUserQuotaPolicy(userId int) (UserQuotaPolicy, error) {
	return getUserQuotaPolicyTx(DB, userId)
}

// userQuotaLocked reports whether quota managers are on and keep the user at the current quota.
func userQuotaLocked(tx *gorm.DB, userId int) (bool, error) {
	if !operation_setting.IsQuotaManagerEnabled() {
		return false, nil
	}
	policy, err := getUserQuotaPolicyTx(tx, userId)
	return policy.Locked, err
}

// resetQuotaTier is a member's next-period tier: the smallest enabled tier within limit
// covering need, else the largest; nil keeps the tier (never raises).
func resetQuotaTier(plans []SubscriptionPlan, currentTotal int64, need int64, limit int64) *SubscriptionPlan {
	var covering, largest *SubscriptionPlan
	for i := range plans {
		plan := &plans[i]
		if !plan.Enabled || !QuotaAmountWithin(plan.TotalAmount, limit) {
			continue
		}
		if largest == nil || plan.TotalAmount > largest.TotalAmount {
			largest = plan
		}
		if plan.TotalAmount >= need && (covering == nil || plan.TotalAmount < covering.TotalAmount) {
			covering = plan
		}
	}
	target := covering
	if target == nil {
		target = largest
	}
	if target == nil || !quotaTierAbove(currentTotal, target.TotalAmount) {
		return nil
	}
	return target
}

// resetQuotaTierTx moves a member down at the monthly reset; true when the plan changed. plan
// is the subscription's plan before. A locked member gets the tier covering last period's spend
// and is told, since usage pauses there. Anyone else gets a quarter more than that spend, like
// the initial tier seeding, so a normal month stays under the 80% reminder; their unlimited
// tier is kept and the drop is not told, since a used-up tier still rises automatically.
func resetQuotaTierTx(tx *gorm.DB, sub *UserSubscription, plan *SubscriptionPlan, lastUsed int64) (bool, error) {
	limit := operation_setting.GetQuotaResetMaxAmount()
	if limit <= 0 || !operation_setting.IsQuotaTierEnabled() {
		return false, nil
	}
	locked, err := userQuotaLocked(tx, sub.UserId)
	if err != nil {
		return false, err
	}
	need := lastUsed
	if !locked {
		if sub.AmountTotal <= 0 {
			return false, nil
		}
		need = lastUsed + lastUsed/4
	}
	var plans []SubscriptionPlan
	if err := tx.Where("enabled = ?", true).Find(&plans).Error; err != nil {
		return false, err
	}
	target := resetQuotaTier(plans, sub.AmountTotal, need, limit)
	if target == nil {
		return false, nil
	}
	target.NormalizeDefaults()
	fromAmount := sub.AmountTotal
	if _, err := switchSubscriptionPlanTx(tx, sub, plan, target); err != nil {
		return false, err
	}
	if !locked {
		return true, nil
	}
	notice := SubscriptionTierDropNotice{UserId: sub.UserId, UserSubscriptionId: sub.Id, PlanId: target.Id,
		FromAmount: fromAmount, ToAmount: target.TotalAmount, LastUsed: lastUsed, CreatedAt: common.GetTimestamp()}
	return true, tx.Create(&notice).Error
}

// ListSubscriptionTierDropNotices is the drops not yet told, oldest first.
func ListSubscriptionTierDropNotices(limit int) ([]SubscriptionTierDropNotice, error) {
	var notices []SubscriptionTierDropNotice
	err := DB.Order("id asc").Limit(limit).Find(&notices).Error
	return notices, err
}

// DeleteSubscriptionTierDropNotice drops a told notice.
func DeleteSubscriptionTierDropNotice(id int) error {
	return DB.Delete(&SubscriptionTierDropNotice{}, id).Error
}

// QuotaAmountWithin reports whether a tier quota fits a limit: 0 = no limit; an unlimited
// plan (0) is above every limit.
func QuotaAmountWithin(total int64, limit int64) bool {
	if limit <= 0 {
		return true
	}
	return total > 0 && total <= limit
}

// QuotaTierLock is a locked user's used-up tier: requests stop until the monthly reset or a
// quota manager changes the quota.
type QuotaTierLock struct {
	UserId         int
	SubscriptionId int
	PlanTitle      string
	AmountTotal    int64
	AmountUsed     int64
}

// QuotaTierLockError is returned by the subscription pre-consume of a locked user.
type QuotaTierLockError struct {
	Lock QuotaTierLock
}

func (e *QuotaTierLockError) Error() string {
	return "subscription quota tier locked"
}

// quotaTierLockTx is the user's lock now, nil without one. subs are the active subscriptions
// after their resets.
func quotaTierLockTx(tx *gorm.DB, userId int, subs []UserSubscription, now int64) (*QuotaTierLock, error) {
	if !quotaTierUsedUp(subs, now) {
		return nil, nil
	}
	locked, err := userQuotaLocked(tx, userId)
	if err != nil || !locked {
		return nil, err
	}
	current := currentSubscription(subs)
	lock := &QuotaTierLock{UserId: userId, SubscriptionId: current.Id, AmountTotal: current.AmountTotal, AmountUsed: current.AmountUsed}
	if plan, err := getSubscriptionPlanByIdTx(tx, current.PlanId); err == nil {
		lock.PlanTitle = plan.Title
	}
	return lock, nil
}

// GetQuotaTierLock is the user's lock now, nil without one.
func GetQuotaTierLock(userId int) (*QuotaTierLock, error) {
	if !operation_setting.IsQuotaManagerEnabled() || userId <= 0 {
		return nil, nil
	}
	now := GetDBTimestamp()
	var subs []UserSubscription
	if err := activeUserSubscriptions(DB, userId, now).Find(&subs).Error; err != nil {
		return nil, err
	}
	return quotaTierLockTx(DB, userId, subs, now)
}

// IsUserQuotaLocked reports whether the user is kept at the current quota (quota managers on).
func IsUserQuotaLocked(userId int) (bool, error) {
	return userQuotaLocked(DB, userId)
}

// ClaimQuotaTierLockAlert reports whether the lock of the subscription at amountTotal is yet to
// be told, and records it. The subscription row lock serializes the charge and the task.
func ClaimQuotaTierLockAlert(subscriptionId int, amountTotal int64) (bool, error) {
	claimed := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		var sub UserSubscription
		if err := lockForUpdate(tx).Select("id").Where("id = ?", subscriptionId).Take(&sub).Error; err != nil {
			return err
		}
		var alert SubscriptionTierLockAlert
		found := tx.Where("user_subscription_id = ?", subscriptionId).Limit(1).Find(&alert)
		if found.Error != nil {
			return found.Error
		}
		now := common.GetTimestamp()
		if found.RowsAffected > 0 {
			if alert.AmountTotal == amountTotal {
				return nil
			}
			claimed = true
			return tx.Model(&alert).Updates(map[string]any{"amount_total": amountTotal, "created_at": now}).Error
		}
		claimed = true
		return tx.Create(&SubscriptionTierLockAlert{UserSubscriptionId: subscriptionId, AmountTotal: amountTotal, CreatedAt: now}).Error
	})
	return claimed, err
}

// ReleaseQuotaTierLockAlert forgets a claim whose notice could not be sent, so the next run retries.
func ReleaseQuotaTierLockAlert(subscriptionId int) error {
	return DB.Where("user_subscription_id = ?", subscriptionId).Delete(&SubscriptionTierLockAlert{}).Error
}

// ClearLiftedQuotaTierLockAlerts drops the records of subscriptions with quota again (a reset, a
// raise, a deletion), so their next lock notifies again.
func ClearLiftedQuotaTierLockAlerts() error {
	var alerts []SubscriptionTierLockAlert
	if err := DB.Find(&alerts).Error; err != nil || len(alerts) == 0 {
		return err
	}
	ids := make([]int, len(alerts))
	for i, alert := range alerts {
		ids[i] = alert.UserSubscriptionId
	}
	var subs []UserSubscription
	if err := DB.Where("id IN ?", ids).Find(&subs).Error; err != nil {
		return err
	}
	now := GetDBTimestamp()
	stillLocked := make(map[int]bool, len(subs))
	for _, sub := range subs {
		stillLocked[sub.Id] = sub.Status == "active" && sub.EndTime > now && quotaTierUsedUp([]UserSubscription{sub}, now)
	}
	lifted := slices.DeleteFunc(ids, func(id int) bool { return stillLocked[id] })
	if len(lifted) == 0 {
		return nil
	}
	return DB.Where("user_subscription_id IN ?", lifted).Delete(&SubscriptionTierLockAlert{}).Error
}

// QuotaMember is a row of the team quota page.
type QuotaMember struct {
	UserId         int                   `json:"user_id"`
	Username       string                `json:"username"`
	DisplayName    string                `json:"display_name"`
	Email          string                `json:"email"`
	OrgPath        string                `json:"org_path"`
	Status         int                   `json:"status"`
	Managers       []QuotaManagerContact `json:"managers"`
	ManagerSource  string                `json:"manager_source"`
	SubscriptionId int                   `json:"subscription_id"`
	PlanId         int                   `json:"plan_id"`
	PlanTitle      string                `json:"plan_title"`
	AmountTotal    int64                 `json:"amount_total"`
	AmountUsed     int64                 `json:"amount_used"`
	NextResetTime  int64                 `json:"next_reset_time"`
	Policy         UserQuotaPolicy       `json:"policy"`
	// PolicyUpdatedByName is empty for the default policy.
	PolicyUpdatedByName string `json:"policy_updated_by_name"`
	// Paused: locked and used up, so requests stop.
	Paused bool `json:"paused"`
}

// ListQuotaMembers pages the people the manager manages (all: everyone, for administrators);
// the keyword matches username, display name or email case-insensitively.
func ListQuotaMembers(managerId int, all bool, keyword string, startIdx int, num int) ([]QuotaMember, int, error) {
	graph, err := cachedQuotaManagerGraph()
	if err != nil {
		return nil, 0, err
	}
	needle := strings.ToLower(strings.TrimSpace(keyword))
	ids := make([]int, 0)
	resolutions := make(map[int]QuotaManagerResolution)
	for _, id := range graph.order {
		person := graph.people[id]
		if needle != "" && !strings.Contains(strings.ToLower(person.Username), needle) &&
			!strings.Contains(strings.ToLower(person.DisplayName), needle) && !strings.Contains(strings.ToLower(person.Email), needle) {
			continue
		}
		resolution := graph.resolve(id)
		if !all && (id == managerId || !resolution.Has(managerId)) {
			continue
		}
		ids = append(ids, id)
		resolutions[id] = resolution
	}
	total := len(ids)
	page := ids[min(max(startIdx, 0), total):min(max(startIdx, 0)+max(num, 0), total)]
	members := make([]QuotaMember, 0, len(page))
	if len(page) == 0 {
		return members, total, nil
	}

	now := GetDBTimestamp()
	var subs []UserSubscription
	if err := billableSubscriptions(DB.Where("user_id IN ?", page), now).Find(&subs).Error; err != nil {
		return nil, 0, err
	}
	subsByUser := make(map[int][]UserSubscription, len(page))
	for _, sub := range subs {
		subsByUser[sub.UserId] = append(subsByUser[sub.UserId], sub)
	}
	var policies []UserQuotaPolicy
	if err := DB.Where("user_id IN ?", page).Find(&policies).Error; err != nil {
		return nil, 0, err
	}
	policyByUser := make(map[int]UserQuotaPolicy, len(policies))
	for _, policy := range policies {
		policyByUser[policy.UserId] = policy
	}
	var plans []SubscriptionPlan
	if err := DB.Find(&plans).Error; err != nil {
		return nil, 0, err
	}
	planTitles := make(map[int]string, len(plans))
	for _, plan := range plans {
		planTitles[plan.Id] = plan.Title
	}
	managersEnabled := operation_setting.IsQuotaManagerEnabled()
	for _, id := range page {
		person := graph.people[id]
		policy := policyByUser[id]
		member := QuotaMember{
			UserId: id, Username: person.Username, DisplayName: person.DisplayName, Email: person.Email,
			OrgPath: person.OrgPath, Status: person.Status, Managers: resolutions[id].Managers,
			ManagerSource: resolutions[id].Source, Policy: policy,
		}
		if member.Policy.UserId == 0 {
			member.Policy.UserId = id
		}
		if updater, ok := graph.people[policy.UpdatedBy]; ok && policy.UpdatedBy > 0 {
			member.PolicyUpdatedByName = updater.contact().Name
		}
		if current := currentSubscription(subsByUser[id]); current != nil {
			member.SubscriptionId = current.Id
			member.PlanId = current.PlanId
			member.PlanTitle = planTitles[current.PlanId]
			member.AmountTotal = current.AmountTotal
			member.AmountUsed = current.AmountUsed
			member.NextResetTime = current.NextResetTime
			member.Paused = managersEnabled && policy.Locked && quotaTierUsedUp(subsByUser[id], now)
		}
		members = append(members, member)
	}
	return members, total, nil
}

// QuotaPolicyChange is a quota manager's change of a user's tier and policy.
type QuotaPolicyChange struct {
	Plan          SubscriptionPlan
	PreviousTotal int64 // 0 = no tier before
	AmountUsed    int64
	Policy        UserQuotaPolicy
}

// SetUserQuotaByManager moves the user to the plan (planId 0 keeps the tier) in place, the used
// amount carried over, and saves whether the quota is locked. Permission checks are the caller's.
func SetUserQuotaByManager(userId int, planId int, locked bool, actorId int) (*QuotaPolicyChange, error) {
	if userId <= 0 || planId < 0 {
		return nil, common.NewMessage("Invalid parameters")
	}
	change := &QuotaPolicyChange{}
	switchedId := 0
	groupChanged := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		var userRow User
		if err := lockForUpdate(tx).Select("id").Where("id = ?", userId).First(&userRow).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return common.NewMessage("Employee does not exist or has been deleted")
			}
			return err
		}
		now := GetDBTimestamp()
		var subs []UserSubscription
		if err := activeUserSubscriptions(lockForUpdate(tx), userId, now).Order("id asc").Find(&subs).Error; err != nil {
			return err
		}
		current := currentSubscription(subs)
		if current != nil {
			change.PreviousTotal = current.AmountTotal
			change.AmountUsed = current.AmountUsed
		}
		if planId > 0 {
			var plan SubscriptionPlan
			if err := tx.Where("id = ? AND enabled = ?", planId, true).First(&plan).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return common.NewMessage("The selected quota tier does not exist or is disabled")
				}
				return err
			}
			plan.NormalizeDefaults()
			change.Plan = plan
			switch {
			case current == nil:
				sub, err := CreateUserSubscriptionFromPlanTx(tx, userId, &plan, SubscriptionSourceQuotaIncrease)
				if err != nil {
					return err
				}
				groupChanged = sub.PrevUserGroup != ""
				if err := carryOverPeriodUsageTx(tx, sub, &plan); err != nil {
					return err
				}
				change.AmountUsed = sub.AmountUsed
			case current.PlanId != plan.Id:
				previous, err := getSubscriptionPlanByIdTx(tx, current.PlanId)
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				switchedId = current.Id
				if groupChanged, err = switchSubscriptionPlanTx(tx, current, previous, &plan); err != nil {
					return err
				}
			}
		} else if current != nil {
			plan, err := getSubscriptionPlanByIdTx(tx, current.PlanId)
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if plan != nil {
				change.Plan = *plan
			}
			change.Plan.TotalAmount = current.AmountTotal
		}
		change.Policy = UserQuotaPolicy{UserId: userId, Locked: locked, UpdatedBy: actorId, UpdatedAt: common.GetTimestamp()}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "user_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"locked", "updated_by", "updated_at"}),
		}).Create(&change.Policy).Error
	})
	if err != nil {
		return nil, err
	}
	if switchedId > 0 {
		_, _ = getSubscriptionPlanInfoCache().DeleteMany([]string{subscriptionPlanInfoCacheKey(switchedId)})
	}
	if groupChanged {
		refreshSubscriptionUserGroupCache(userId, common.LogText("quota manager change"))
	}
	return change, nil
}
