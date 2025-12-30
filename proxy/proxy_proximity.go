package proxy

import (
	"log"
	"math"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

type Proximity struct {
	mu             sync.Mutex
	infrastructure *Infrastructure
	alpha          float64
	beta           float64
	decayFunction  string
	latencies      map[string]float64 // latency to nodeId
	instanceLoads  map[string]int     // instanceId -> requests handled
	latencyHistory map[string][]int   // instanceId -> latency samples
}

func NewProximity(infrastructure *Infrastructure) *Proximity {
	alpha, _ := strconv.ParseFloat(os.Getenv("QEDGEPROXY_PROXIMITY_ALPHA"), 64)
	beta, _ := strconv.ParseFloat(os.Getenv("QEDGEPROXY_PROXIMITY_BETA"), 64)
	decayFunction := os.Getenv("QEDGEPROXY_PROXIMITY_DECAY_FUNCTION")

	proxy := &Proximity{
		infrastructure: infrastructure,
		alpha:          alpha,
		beta:           beta,
		decayFunction:  decayFunction,
		latencies:      make(map[string]float64),
		instanceLoads:  make(map[string]int),
		latencyHistory: make(map[string][]int),
	}

	go proxy.startLatencyUpdater()

	return proxy
}

func (proxy *Proximity) startLatencyUpdater() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		<-ticker.C

		for nodeId, latency := range proxy.infrastructure.NodeLatencies {
			proxy.latencies[nodeId] = float64(latency)
		}
	}
}

func (p *Proximity) selectServiceInstance(service *Service) *ServiceInstance {
	w, err := p.computeWeights(service)
	if err != nil || len(w) == 0 {
		return nil
	}
	// (Optional) debug
	type row struct {
		id   string
		host string
		w    float64
	}
	rows := make([]row, 0, len(service.Instances))
	for i, inst := range service.Instances {
		rows = append(rows, row{inst.Id, inst.HostNodeId, w[i]})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].w > rows[j].w })
	log.Printf("Weights (top first):")
	for _, r := range rows {
		log.Printf("  inst=%s host=%s weight=%.6f", r.id, r.host, r.w)
	}
	return p.selectByWeights(service, w)
}

func (p *Proximity) storeLatency(service *Service, instance *ServiceInstance, latency int) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Maintain moving window of last 50 latencies
	history := append(p.latencyHistory[instance.Id], latency)
	if len(history) > 50 {
		history = history[len(history)-50:]
	}
	p.latencyHistory[instance.Id] = history
}

func (p *Proximity) handleInstanceAdded(serviceName string, instance *ServiceInstance) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if _, ok := p.instanceLoads[instance.Id]; !ok {
		p.instanceLoads[instance.Id] = 0
	}
}

func (p *Proximity) handleInstanceRemoved(serviceName string, instanceId string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	delete(p.instanceLoads, instanceId)
	delete(p.latencyHistory, instanceId)
}

func (p *Proximity) computeWeights(svc *Service) ([]float64, error) {
	N := len(svc.Instances)
	if N == 0 {
		return nil, nil
	}
	// guard rails
	if p.alpha < 0 {
		p.alpha = 0
	}
	if p.alpha > 1 {
		p.alpha = 1
	}
	if p.beta <= 0 {
		p.beta = 1
	} // default β

	// Step 1: gather latencies with localhost fix
	lat := make([]float64, N)
	const eps = 1e-9
	proxyNodeId := os.Getenv("QEDGEPROXY_NODE_ID")
	for i, inst := range svc.Instances {
		// Apply the paper's "localrtt" floor when the instance is on the same node.
		if inst.HostNodeId == proxyNodeId {
			lat[i] = 3
			continue
		}

		l, ok := p.latencies[inst.HostNodeId]
		if !ok {
			// no measurement -> fall back to a large latency so it gets small weight
			l = 1e9
		}
		// never allow zero/negative
		if l <= 0 {
			l = eps
		}
		lat[i] = l
	}

	// Step 2: compute fβ(l) per instance
	f := make([]float64, N)
	switch p.decayFunction {
	case "inverse":
		for i := range f {
			f[i] = 1.0 / (p.beta * lat[i])
		}
	case "power":
		for i := range f {
			f[i] = 1.0 / math.Pow(lat[i], p.beta)
		}
	case "exponential":
		for i := range f {
			f[i] = math.Exp(-p.beta * lat[i])
		}
	default:
		for i := range f {
			f[i] = math.Exp(-p.beta * lat[i]) // sensible default
		}
	}

	// Step 3: normalize fβ to probabilities P(φi) (Eq. 2)
	sumF := 0.0
	for _, v := range f {
		sumF += v
	}
	P := make([]float64, N)
	if sumF <= 0 || math.IsInf(sumF, 0) || math.IsNaN(sumF) {
		// fallback: uniform proximity term
		for i := range P {
			P[i] = 1.0 / float64(N)
		}
	} else {
		for i := range P {
			P[i] = f[i] / sumF
		}
	}

	// Step 4: mix proximity with uniform via α (Eq. 6)
	w := make([]float64, N)
	u := 1.0 / float64(N)
	sumW := 0.0
	for i := range w {
		w[i] = (1.0-p.alpha)*u + p.alpha*P[i]
		sumW += w[i]
	}

	// Step 5: final normalization (numerical safety)
	if sumW > 0 {
		for i := range w {
			w[i] /= sumW
		}
	}
	return w, nil
}

// Optional: select an instance according to weights (roulette-wheel)
func (p *Proximity) selectByWeights(svc *Service, w []float64) *ServiceInstance {
	if len(svc.Instances) == 0 {
		return nil
	}
	r := rand.Float64()
	acc := 0.0
	for i, wi := range w {
		acc += wi
		if r <= acc {
			sel := svc.Instances[i]
			if p.instanceLoads != nil {
				p.instanceLoads[sel.Id]++
			}
			return sel
		}
	}
	return svc.Instances[len(svc.Instances)-1]
}

// Optional: convert target weights w_i into iptables per-rule probabilities P_i (Eq. 8).
func WeightsToMarkovRuleProbabilities(w []float64, order []int) []float64 {
	// order is the sequence of indices (0..N-1) you will place as rules; if nil, use 0..N-1
	N := len(w)
	perm := order
	if perm == nil || len(perm) != N {
		perm = make([]int, N)
		for i := range perm {
			perm[i] = i
		}
	}
	P := make([]float64, N)
	remain := 1.0
	for pos := 0; pos < N; pos++ {
		i := perm[pos]
		if pos == N-1 {
			P[pos] = 1.0 // last rule catches all
			break
		}
		// P_pos so that: w_i = P_pos * (product of (1 - previous P))
		// Since (product of (1 - previous P)) = remain, we set:
		if remain > 0 {
			P[pos] = w[i] / remain
			if P[pos] < 0 {
				P[pos] = 0
			}
			if P[pos] > 1 {
				P[pos] = 1
			}
			remain *= (1 - P[pos])
		} else {
			P[pos] = 0
		}
	}
	return P
}
