package proxy

import (
	"log"
	"math"
	"math/rand"
	"sync"
	"time"
)

// DecSARSA is a per-request, decentralised scheduler with average-reward SARSA.
// Actions are currently reachable instances. Reward is binary: 1 if total latency
// <= service.MaxLatency, else 0. We do *policy shaping* to slightly nudge the
// greedy choice toward the closest (by RTT) instance when it is not "hot".
type DecSARSA struct {
	infrastructure *Infrastructure

	// per-service RL agents
	agentsMu sync.RWMutex
	agents   map[string]*rlAgent

	// latency memory to compute state features and for basic observability
	latMu              sync.RWMutex
	perInstanceLat     map[string][]LatencyRecord
	perInstanceProcLat map[string][]LatencyRecord

	// learning & state
	stateWindow       time.Duration
	random            *rand.Rand
	defaultEpsilon    float64
	minEpsilon        float64
	epsDecay          float64
	alpha             float64 // step-size for Q
	beta              float64 // step-size for avg-reward baseline
	stateBinsLocal    []int   // ms cutoffs for processing-latency proxy (LOCAL view)
	stateBinsNet      []int64 // ms cutoffs for best non-local RTT
	maxHistoryPerInst int

	// policy-shaping knobs
	adviceProb    float64 // probability to apply "closest-not-hot" Q nudge
	adviceBonus   float64 // how much to nudge (Q units)
	hystMs        int     // hysteresis for hot test
	hotFracOfMax  float64 // instance hot if Pctl >= hotFracOfMax * MaxLatency
	minPctlN      int     // min number of samples to compute percentile
	hotPercentile float64 // e.g., 0.90 = P90
}

// saRecord pairs (state,action,time) taken for a particular instance so that
// when the completion arrives we update the correct (s,a).
type saRecord struct {
	state string
	act   int
	t     time.Time
}

// rlAgent stores Q-values and pending per-instance (state,action) queues.
type rlAgent struct {
	svcName   string
	mu        sync.RWMutex
	actions   []string              // instance IDs aligned with Q columns
	Q         map[string][]float64  // Q[stateKey][actionIdx]
	avgReward float64               // differential average-reward baseline (EMA-like)
	lastAvgR  float64               // last avgReward seen (for ε decay gating)
	epsilon   float64               // ε-greedy exploration
	pending   map[string][]saRecord // instanceID -> FIFO of (s,a) to match completions
}

// NewDecSARSA constructs the RL-based proxy implementation.
func NewDecSARSA(infra *Infrastructure) *DecSARSA {
	return &DecSARSA{
		infrastructure:     infra,
		agents:             make(map[string]*rlAgent),
		perInstanceLat:     make(map[string][]LatencyRecord),
		perInstanceProcLat: make(map[string][]LatencyRecord),

		stateWindow:    10 * time.Second,
		random:         rand.New(rand.NewSource(time.Now().UnixNano())),
		defaultEpsilon: 0.10,
		minEpsilon:     0.05, // floor exploration to 5%
		epsDecay:       0.92, // decay only when avgReward improves
		alpha:          0.25,
		beta:           0.05,

		// Tight around typical QoS<=80 ms; overflow bin above 80.
		stateBinsLocal: []int{20, 30, 40, 50, 60, 70, 75, 80},
		// Edge-ish RTTs; overflow above 64.
		stateBinsNet: []int64{2, 4, 6, 8, 12, 16, 24, 32, 48, 64},

		maxHistoryPerInst: 200,

		// Policy-shaping controls
		adviceProb:    0.5,  // apply shaping ~50% of greedy selections
		adviceBonus:   0.15, // Q bump for closest when not hot
		hystMs:        5,    // hysteresis to avoid flip/flop
		hotFracOfMax:  0.80, // "hot" if Pctl >= 0.8 * MaxLatency
		minPctlN:      10,   // need 20 samples to trust Pctl
		hotPercentile: 0.90, // use P90 for "hot" test
	}
}

// ----------------------- ProxyInterface methods -----------------------

// selectServiceInstance picks an instance per request using ε-greedy SARSA.
// We *shape* the greedy Q-row by giving a small bonus to the closest instance
// if it is not "hot". We do not override the RL policy; we only bias it.
func (p *DecSARSA) selectServiceInstance(service *Service) *ServiceInstance {
	if service == nil {
		return nil
	}
	ag := p.getOrInitAgent(service)

	// Build current (discretised) state from LOCAL view of processing load
	state := p.buildStateKey(service)

	// Fast path: ε-explore
	ag.mu.RLock()
	eps := ag.epsilon
	actions := append([]string(nil), ag.actions...)
	ag.mu.RUnlock()
	if len(actions) == 0 {
		return nil
	}
	if p.random.Float64() < eps {
		idx := p.random.Intn(len(actions))
		chosenID := actions[idx]
		p.enqueuePending(ag, chosenID, state, idx)
		return getInstanceById(service.Instances, chosenID)
	}

	// Greedy: get Q-row (copy; we may shape it)
	ag.mu.RLock()
	qRow, haveRow := ag.Q[state]
	ag.mu.RUnlock()
	if !haveRow || len(qRow) != len(actions) {
		// unseen state: uniform random to avoid index-0 bias
		idx := p.random.Intn(len(actions))
		chosenID := actions[idx]
		p.enqueuePending(ag, chosenID, state, idx)
		return getInstanceById(service.Instances, chosenID)
	}
	qView := append([]float64(nil), qRow...) // copy

	// Policy shaping: with some probability, nudge the closest instance if *not hot*
	if p.random.Float64() < p.adviceProb {
		cIdx := p.closestActionIdx(service, actions)
		if cIdx >= 0 {
			cID := actions[cIdx]
			if !p.instanceHot(service, cID) {
				// Require that closest path isn't silly-expensive vs QoS (already filtered in action set)
				qView[cIdx] += p.adviceBonus
			}
		}
	}

	// Argmax with random tie-breaking
	best := qView[0]
	ties := []int{0}
	for i := 1; i < len(qView); i++ {
		if qView[i] > best {
			best = qView[i]
			ties = ties[:0]
			ties = append(ties, i)
		} else if qView[i] == best {
			ties = append(ties, i)
		}
	}
	idx := ties[p.random.Intn(len(ties))]
	chosenID := actions[idx]
	p.enqueuePending(ag, chosenID, state, idx)
	return getInstanceById(service.Instances, chosenID)
}

// storeLatency is invoked when a request completes; apply differential SARSA.
func (p *DecSARSA) storeLatency(service *Service, instance *ServiceInstance, latency int) {
	if service == nil || instance == nil {
		return
	}
	now := time.Now()

	// --- keep history (for state & hot tests) ---
	p.latMu.Lock()
	p.perInstanceLat[instance.Id] = append(p.perInstanceLat[instance.Id], LatencyRecord{Timestamp: now, Latency: latency})
	if len(p.perInstanceLat[instance.Id]) > p.maxHistoryPerInst {
		p.perInstanceLat[instance.Id] = p.perInstanceLat[instance.Id][len(p.perInstanceLat[instance.Id])-p.maxHistoryPerInst:]
	}
	net := p.infrastructure.NodeLatencies[instance.HostNodeId]
	proc := latency - int(net)
	if proc < 0 {
		proc = 0
	}
	p.perInstanceProcLat[instance.Id] = append(p.perInstanceProcLat[instance.Id], LatencyRecord{Timestamp: now, Latency: proc})
	if len(p.perInstanceProcLat[instance.Id]) > p.maxHistoryPerInst {
		p.perInstanceProcLat[instance.Id] = p.perInstanceProcLat[instance.Id][len(p.perInstanceProcLat[instance.Id])-p.maxHistoryPerInst:]
	}
	p.latMu.Unlock()

	// --- RL update ---
	ag := p.getOrInitAgent(service)

	// Reward
	r := 0.0
	if latency >= 0 && latency <= int(service.MaxLatency) {
		r = 1.0
	}

	// Pop earliest pending (s,a) for THIS instance
	var rec saRecord
	found := false
	ag.mu.Lock()
	queue := ag.pending[instance.Id]
	if len(queue) > 0 {
		rec = queue[0]
		ag.pending[instance.Id] = queue[1:]
		found = true
	}
	ag.mu.Unlock()
	if !found {
		// No matching (s,a). Do nothing except clamp ε floor.
		ag.mu.Lock()
		if ag.epsilon < p.minEpsilon {
			ag.epsilon = p.minEpsilon
		}
		ag.mu.Unlock()
		return
	}

	// On-policy next state/action
	sPrime := p.buildStateKey(service)
	aPrime := p.egreedyChoose(ag, sPrime)

	// TD update
	ag.mu.Lock()
	qSA := p.qValue(ag, rec.state, rec.act)
	qSPrimeAprime := p.qValue(ag, sPrime, aPrime)
	delta := r - ag.avgReward + qSPrimeAprime - qSA

	// Update average-reward baseline and Q
	prevAvg := ag.avgReward
	ag.avgReward += p.beta * delta
	p.setQValue(ag, rec.state, rec.act, qSA+p.alpha*delta)

	// ε decay: only when avgReward improved by a small margin
	if ag.avgReward > prevAvg+0.002 { // small improvement threshold
		ag.epsilon *= p.epsDecay
		if ag.epsilon < p.minEpsilon {
			ag.epsilon = p.minEpsilon
		}
	}
	ag.lastAvgR = ag.avgReward
	ag.mu.Unlock()
}

// handleInstanceAdded ensures agent exists; actions are aligned on next selection.
func (p *DecSARSA) handleInstanceAdded(serviceName string, instance *ServiceInstance) {
	if instance == nil {
		return
	}
	svc := p.infrastructure.Services[serviceName]
	if svc == nil {
		return
	}
	_ = p.getOrInitAgent(svc)
}

// handleInstanceRemoved purges local histories; actions realign automatically.
func (p *DecSARSA) handleInstanceRemoved(serviceName string, instanceId string) {
	p.latMu.Lock()
	delete(p.perInstanceLat, instanceId)
	delete(p.perInstanceProcLat, instanceId)
	p.latMu.Unlock()
}

// ----------------------------- internals -----------------------------

func (p *DecSARSA) getOrInitAgent(service *Service) *rlAgent {
	p.agentsMu.Lock()
	defer p.agentsMu.Unlock()

	ag, ok := p.agents[service.Name]
	if !ok {
		ag = &rlAgent{
			svcName:   service.Name,
			Q:         make(map[string][]float64),
			epsilon:   p.defaultEpsilon,
			avgReward: 0.0,
			lastAvgR:  0.0,
			pending:   make(map[string][]saRecord),
		}
		p.agents[service.Name] = ag
	}

	// Align action set to current "reachable" instances
	// Loosen prune: keep instances whose RTT < 0.8 * τ (leave headroom for processing).
	items := make([]string, 0, len(service.Instances))
	headroom := int64(float64(service.MaxLatency) * 0.8)
	for _, inst := range service.Instances {
		net := p.infrastructure.NodeLatencies[inst.HostNodeId]
		if net <= headroom {
			items = append(items, inst.Id)
		}
	}
	// Fallback: if filter removed everything, keep all
	if len(items) == 0 {
		for _, inst := range service.Instances {
			items = append(items, inst.Id)
		}
	}
	p.ensureActionsAligned(ag, items)
	return ag
}

func (p *DecSARSA) ensureActionsAligned(ag *rlAgent, items []string) {
	ag.mu.Lock()
	defer ag.mu.Unlock()

	indexOf := make(map[string]int)
	for i, id := range ag.actions {
		indexOf[id] = i
	}
	newActions := make([]string, len(items))
	copy(newActions, items)

	if ag.Q == nil {
		ag.Q = make(map[string][]float64)
	}
	for s, oldQ := range ag.Q {
		newQ := make([]float64, len(newActions))
		for j, id := range newActions {
			if idx, ok := indexOf[id]; ok && idx < len(oldQ) {
				newQ[j] = oldQ[idx]
			} else {
				newQ[j] = 0.0
			}
		}
		ag.Q[s] = newQ
	}

	if ag.pending == nil {
		ag.pending = make(map[string][]saRecord)
	}
	newPending := make(map[string][]saRecord, len(newActions))
	for _, id := range newActions {
		if q, ok := ag.pending[id]; ok {
			newPending[id] = q
		}
	}
	ag.pending = newPending
	ag.actions = newActions
}

// ε-greedy (used for next-state action in SARSA and for sPrime selection)
func (p *DecSARSA) egreedyChoose(ag *rlAgent, state string) int {
	ag.mu.RLock()
	eps := ag.epsilon
	numA := len(ag.actions)
	qRow, haveRow := ag.Q[state]
	ag.mu.RUnlock()

	if numA == 0 {
		return 0
	}
	if p.random.Float64() < eps {
		return p.random.Intn(numA)
	}
	if !haveRow || len(qRow) != numA {
		return p.random.Intn(numA)
	}

	// Argmax with random tie-breaking
	best := qRow[0]
	ties := []int{0}
	for i := 1; i < numA; i++ {
		if qRow[i] > best {
			best = qRow[i]
			ties = ties[:0]
			ties = append(ties, i)
		} else if qRow[i] == best {
			ties = append(ties, i)
		}
	}
	return ties[p.random.Intn(len(ties))]
}

func (p *DecSARSA) qValue(ag *rlAgent, state string, a int) float64 {
	row, ok := ag.Q[state]
	if !ok || a >= len(row) {
		ag.Q[state] = make([]float64, len(ag.actions))
		return 0.0
	}
	return row[a]
}

func (p *DecSARSA) setQValue(ag *rlAgent, state string, a int, v float64) {
	row, ok := ag.Q[state]
	if !ok || len(row) != len(ag.actions) {
		row = make([]float64, len(ag.actions))
	}
	if a < 0 || a >= len(row) {
		return
	}
	row[a] = v
	ag.Q[state] = row
}

func (p *DecSARSA) enqueuePending(ag *rlAgent, instID string, state string, idx int) {
	ag.mu.Lock()
	if ag.pending == nil {
		ag.pending = make(map[string][]saRecord)
	}
	ag.pending[instID] = append(ag.pending[instID], saRecord{
		state: state, act: idx, t: time.Now(),
	})
	ag.mu.Unlock()
}

// ----------------------------- state & features -----------------------------

// buildStateKey composes a discrete state from two features:
//   - L: a bin of the LOCAL processing latency across this proxy's local instances
//   - N: a bin of the best (lowest) non-local RTT among nodes hosting this service's instances
//
// If no local instances exist/recent samples unavailable, fall back to global average.
func (p *DecSARSA) buildStateKey(service *Service) string {
	now := time.Now()
	localProc := p.localProcLatency(service, now, p.stateWindow)
	if localProc < 0 { // sentinel: no local samples
		localProc = p.averageProcLatency(service, now, p.stateWindow)
	}
	bestRemote := p.bestRemoteRTT(service)

	Lbin := p.binInt(localProc, p.stateBinsLocal)
	Nbin := p.binInt64(bestRemote, p.stateBinsNet)

	return stateKey(Lbin, Nbin)
}

// localProcLatency: average processing latency over instances hosted on *this* node (RTT==0).
// returns -1 if no local data found in window.
func (p *DecSARSA) localProcLatency(service *Service, now time.Time, win time.Duration) int {
	p.latMu.RLock()
	defer p.latMu.RUnlock()
	if service == nil || len(service.Instances) == 0 {
		return -1
	}
	var sum, cnt int
	cut := now.Add(-win)
	for _, inst := range service.Instances {
		if p.infrastructure.NodeLatencies[inst.HostNodeId] != 0 {
			continue // not local to this proxy
		}
		h := p.perInstanceProcLat[inst.Id]
		for i := len(h) - 1; i >= 0; i-- {
			if h[i].Timestamp.Before(cut) {
				break
			}
			sum += h[i].Latency
			cnt++
		}
	}
	if cnt == 0 {
		return -1
	}
	return sum / cnt
}

// average across all instances (global fallback)
func (p *DecSARSA) averageProcLatency(service *Service, now time.Time, win time.Duration) int {
	p.latMu.RLock()
	defer p.latMu.RUnlock()

	if service == nil || len(service.Instances) == 0 {
		return 0
	}
	var sum, cnt int
	cut := now.Add(-win)
	for _, inst := range service.Instances {
		h := p.perInstanceProcLat[inst.Id]
		for i := len(h) - 1; i >= 0; i-- {
			if h[i].Timestamp.Before(cut) {
				break
			}
			sum += h[i].Latency
			cnt++
		}
	}
	if cnt == 0 {
		return 0
	}
	return sum / cnt
}

func (p *DecSARSA) bestRemoteRTT(service *Service) int64 {
	if service == nil {
		return 0
	}
	var best int64 = math.MaxInt64
	seen := false
	for _, inst := range service.Instances {
		rt := p.infrastructure.NodeLatencies[inst.HostNodeId]
		if rt == 0 {
			continue // local
		}
		if rt < best {
			best = rt
			seen = true
		}
	}
	if !seen {
		return 0
	}
	return best
}

func (p *DecSARSA) binInt(v int, cuts []int) int {
	for i, c := range cuts {
		if v <= c {
			return i
		}
	}
	return len(cuts)
}

func (p *DecSARSA) binInt64(v int64, cuts []int64) int {
	for i, c := range cuts {
		if v <= c {
			return i
		}
	}
	return len(cuts)
}

func stateKey(Lbin, Nbin int) string {
	return "L:" + itoa(Lbin) + "|N:" + itoa(Nbin)
}

// ----------------------------- policy shaping helpers -----------------------------

// closestActionIdx returns the index in actions of the instance with smallest RTT.
func (p *DecSARSA) closestActionIdx(service *Service, actions []string) int {
	bestIdx := -1
	var bestRTT int64 = math.MaxInt64
	for i, id := range actions {
		inst := getInstanceById(service.Instances, id)
		if inst == nil {
			continue
		}
		rtt := p.infrastructure.NodeLatencies[inst.HostNodeId]
		if rtt < bestRTT {
			bestRTT = rtt
			bestIdx = i
		}
	}
	return bestIdx
}

// instanceHot checks if an instance is "hot" using Pctl (e.g., P90) of processing
// latency over the last window, with min sample requirement and hysteresis.
func (p *DecSARSA) instanceHot(service *Service, instanceID string) bool {
	// collect recent samples
	p.latMu.RLock()
	h := p.perInstanceProcLat[instanceID]
	p.latMu.RUnlock()

	cut := time.Now().Add(-p.stateWindow)
	vals := make([]int, 0, 64)
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Timestamp.Before(cut) {
			break
		}
		vals = append(vals, h[i].Latency)
	}
	if len(vals) < p.minPctlN {
		return false // not enough evidence; treat as not hot
	}
	pctl := percentileInt(vals, p.hotPercentile)
	thr := int(float64(service.MaxLatency)*p.hotFracOfMax) + p.hystMs
	return pctl >= thr
}

// percentileInt: returns floor(p * (n-1)) after sorting ascending.
func percentileInt(vals []int, pctl float64) int {
	if len(vals) == 0 {
		return 0
	}
	// insertion sort (n is small)
	for i := 1; i < len(vals); i++ {
		x := vals[i]
		j := i - 1
		for j >= 0 && vals[j] > x {
			vals[j+1] = vals[j]
			j--
		}
		vals[j+1] = x
	}
	if pctl <= 0 {
		return vals[0]
	}
	if pctl >= 1 {
		return vals[len(vals)-1]
	}
	k := int(pctl * float64(len(vals)-1))
	return vals[k]
}

// ----------------------------- utils -----------------------------

// tiny strconv-free int->string
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	sign := ""
	if i < 0 {
		sign = "-"
		i = -i
	}
	var b [20]byte
	pos := len(b)
	for i > 0 {
		pos--
		b[pos] = byte('0' + (i % 10))
		i /= 10
	}
	if sign != "" {
		pos--
		b[pos] = '-'
	}
	return string(b[pos:])
}

// ----------------------------- diagnostics -----------------------------

// Optional: you can call this to log current policy snapshot.
func (p *DecSARSA) debugDump(serviceName string) {
	p.agentsMu.RLock()
	ag, ok := p.agents[serviceName]
	p.agentsMu.RUnlock()
	if !ok {
		log.Printf("[RL] service %s: no agent\n", serviceName)
		return
	}
	ag.mu.RLock()
	defer ag.mu.RUnlock()
	log.Printf("[RL] service %s: epsilon=%.3f avgR=%.4f actions=%v",
		serviceName, ag.epsilon, ag.avgReward, ag.actions)
}
