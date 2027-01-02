package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/filelock"
)

const (
	purchaseResumeLimit = 2 * time.Hour
	orderAnswerLimit    = 2 * time.Minute
)

type loadBalancerPurchase struct {
	Key               string    `json:"key"`
	Size              string    `json:"size"`
	Service           string    `json:"service"`
	ServiceUID        string    `json:"serviceUid"`
	MonthlyPriceCents int       `json:"monthlyPriceCents"`
	StartedAt         time.Time `json:"startedAt"`
	path              string
	isResumed         bool
}

type closedPurchaseError struct {
	reason error
}

func (e closedPurchaseError) Error() string { return e.reason.Error() }

func (e closedPurchaseError) Unwrap() error { return e.reason }

func purchasePath(clusterID, ownKey string) string {
	name := clusterID
	if ownKey != "" {
		name += fmt.Sprintf("-%x", sha256.Sum256([]byte(ownKey)))
	}
	return filepath.Join(filepath.Dir(cfg.ConfigPath), "load-balancer-orders", name+".json")
}

func lockPurchases(clusterID string) (func(), error) {
	path := purchasePath(clusterID, "")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("prepare to save your order: %w", err)
	}
	unlock, err := filelock.Lock(path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("another command may be ordering a load balancer for this cluster, so nothing was bought. Try again once it finishes: %w", err)
	}
	return unlock, nil
}

func readPurchase(clusterID, ownKey string) (*loadBalancerPurchase, error) {
	path := purchasePath(clusterID, ownKey)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read your unfinished order: %w", err)
	}
	purchase := loadBalancerPurchase{path: path, isResumed: true}
	if err := json.Unmarshal(data, &purchase); err != nil {
		return nil, fmt.Errorf("read your unfinished order in %s: %w", path, err)
	}
	if time.Since(purchase.StartedAt) > purchaseResumeLimit {
		return nil, purchase.forget()
	}
	return &purchase, nil
}

func (p *loadBalancerPurchase) save() error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.WriteFile(p.path, data, 0o600); err != nil {
		_ = p.forget()
		return fmt.Errorf("save your order before paying: %w", err)
	}
	return nil
}

func (p *loadBalancerPurchase) forget() error {
	if err := os.Remove(p.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove your finished order: %w", err)
	}
	return nil
}

func (p *loadBalancerPurchase) isFor(size, service string) bool {
	return p.Size == size && p.Service == service
}

func (p *loadBalancerPurchase) wasReplaced(service kubernetesService, ordered orderedLoadBalancer, flags loadBalancerFlags) bool {
	if service.Metadata.UID != p.ServiceUID {
		return true
	}
	if p.isResumed || flags.idempotencyKey == "" {
		return false
	}
	createdAt, isKnown := parseTime(service.Metadata.CreationTimestamp)
	orderedAt, isOrderKnown := parseTime(ordered.createdAt)
	return !isKnown || !isOrderKnown || createdAt.After(orderedAt)
}

func (p *loadBalancerPurchase) conflict(clusterID string, flags loadBalancerFlags) error {
	if flags.idempotencyKey != "" {
		return errors.New("this --idempotency-key belongs to an order with another size or Service, so nothing was bought. Use a new key for a new purchase")
	}
	command := "brimble cluster lb add " + clusterID + " --size " + p.Size
	if namespace, name, found := strings.Cut(p.Service, "/"); found {
		command += " --service " + name + " --namespace " + namespace
	}
	return fmt.Errorf("you have an unfinished load balancer order for this cluster, so nothing was bought.\n  Finish it with `%s`, or order again after %s", command, p.StartedAt.Add(purchaseResumeLimit).Local().Format("15:04"))
}

func (p *loadBalancerPurchase) mayStillBeOrdering(attempt int) bool {
	return attempt > 1 || (p.isResumed && time.Since(p.StartedAt) < orderAnswerLimit)
}

func (p *loadBalancerPurchase) order() client.LoadBalancerOrder {
	return client.LoadBalancerOrder{Size: p.Size, Payment: client.ClusterPrice{MonthlyPriceCents: p.MonthlyPriceCents}}
}
