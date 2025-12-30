package proxy

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/mitchellh/mapstructure"
)

type Proxy struct {
	k8sClient       *K8sClient
	pmc             *PahoMqttClient
	proxyServerPort int64
	infrastructure  *Infrastructure
	nodeId          string
	simulation      bool
	timeoutMs       int64
	fileMutex       sync.Mutex

	implementation ProxyInterface
}

const instanceChangeTopic = "changes/node/+/service/%[1]s/instance/+"

const pingURLSuffix string = "echo?param1=value1&param2=value2"

func NewProxy(k8sClient *K8sClient, pmc *PahoMqttClient, infrastructure *Infrastructure, proxyServerPort int64,
	nodeId string, simulation bool, implementation ProxyInterface) *Proxy {
	timeoutMs, _ := strconv.ParseInt(getenvDefault("QEDGEPROXY_REQUEST_TIMEOUT_MS", "1000"), 10, 64)

	p := &Proxy{
		k8sClient:       k8sClient,
		pmc:             pmc,
		proxyServerPort: proxyServerPort,
		infrastructure:  infrastructure,
		nodeId:          nodeId,
		simulation:      simulation,
		timeoutMs:       timeoutMs,
		implementation:  implementation,
	}

	return p
}

func (proxy *Proxy) StartHttpServer() {
	port := flag.String("p", fmt.Sprintf("%d", proxy.proxyServerPort), "Port of reverse proxy")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/", proxy.reverseProxyHandler)
	mux.HandleFunc("/echo", proxy.echoHandler)

	go proxy.refreshLatenciesPeriodically(10)

	log.Println("Starting proxy at port " + *port)
	log.Fatal(http.ListenAndServe(":"+(*port), mux))
}

func (proxy *Proxy) reverseProxyHandler(rw http.ResponseWriter, req *http.Request) {
	serviceName := strings.Split(req.Host, ".")[0]
	service := proxy.getServiceData(serviceName)
	instance := proxy.implementation.selectServiceInstance(service)

	if instance == nil || instance.Id == "" {
		rw.WriteHeader(404)
		_, _ = fmt.Fprint(rw, "No server for Host\n")
		return
	}

	var serverUrl string
	if proxy.simulation {
		serverUrl = fmt.Sprintf("http://%s-service:%d", instance.Id, instance.Port)
	} else {
		serverUrl = fmt.Sprintf("http://%s:%d", instance.IpAddress, instance.Port)
	}

	originServerURL, err := url.Parse(serverUrl)
	if err != nil {
		log.Println("Invalid origin server URL")
		return
	}

	// Get the response from the origin server
	start := time.Now()
	originServerResponse, err := proxy.forwardRequest(req, originServerURL, proxy.timeoutMs)
	if err != nil {
		if strings.Contains(err.Error(), "context deadline exceeded") {
			log.Printf("Request to %s timed out", instance.Id)

			latency := int(time.Since(start).Milliseconds())
			go proxy.implementation.storeLatency(service, instance, latency)

			processingLatency := latency - int(proxy.infrastructure.NodeLatencies[instance.HostNodeId])
			go proxy.logLatencyToCSV(start, instance.Id, instance.HostNodeId, latency, processingLatency, http.StatusRequestTimeout)

			rw.WriteHeader(http.StatusRequestTimeout)
			_, _ = fmt.Fprint(rw, err)

			return
		} else {
			rw.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprint(rw, err)
			log.Printf("Error sending request to %s: %s", instance.Id, err.Error())
			go proxy.implementation.storeLatency(service, instance, -1)
			return
		}
	}

	latency := int(time.Since(start).Milliseconds())
	//log.Println("REQUEST FORWARDED")
	//log.Printf("\tInstance: %s\n", instance.Id)
	//log.Printf("\tLatency: %d\n", latency)

	go proxy.implementation.storeLatency(service, instance, latency)

	processingLatency := latency - int(proxy.infrastructure.NodeLatencies[instance.HostNodeId])
	go proxy.logLatencyToCSV(start, instance.Id, instance.HostNodeId, latency, processingLatency, originServerResponse.StatusCode)

	// Return response to the client
	rw.WriteHeader(http.StatusOK)
	io.Copy(rw, originServerResponse.Body)
}

func (proxy *Proxy) echoHandler(rw http.ResponseWriter, req *http.Request) {
	if req.Method != "GET" {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		fmt.Fprintf(rw, "Method not allowed")
		return
	}

	// Get the query parameters from the request
	queryParams := req.URL.Query()

	// Set the Content-Type header to match the request
	contentType := req.Header.Get("Content-Type")
	rw.Header().Set("Content-Type", contentType)

	// Create a response body by encoding the query parameters as JSON
	response := make(map[string]interface{})
	for key, values := range queryParams {
		if len(values) > 0 {
			response[key] = values[0]
		}
	}

	// Encode the response as JSON
	responseJSON, err := json.Marshal(response)
	if err != nil {
		rw.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(rw, "Error encoding response: %v", err)
		return
	}

	// Write the response body back as the response
	rw.WriteHeader(http.StatusOK)
	rw.Write(responseJSON)
}

func (proxy *Proxy) forwardRequest(req *http.Request, originServerURL *url.URL, timeout int64) (*http.Response, error) {
	// Set req Host, URL, and Request URI to forward a request to the origin server
	req.Host = originServerURL.Host
	req.URL.Host = originServerURL.Host
	req.URL.Scheme = originServerURL.Scheme
	req.RequestURI = ""

	client := &http.Client{
		Timeout: time.Duration(timeout) * time.Millisecond,
	}

	return client.Do(req)
}

func (proxy *Proxy) refreshLatenciesPeriodically(refreshTime int) {
	n := 0
	for range time.Tick(time.Second * time.Duration(refreshTime)) {
		n++

		var err error
		proxy.infrastructure.Nodes, err = proxy.k8sClient.GetNodes()
		if err != nil {
			log.Printf("Error getting nodes: %s", err.Error())
		}

		proxy.measureLatencies()

		if n <= 5 {
			log.Println("Latencies refreshed")

			log.Printf("Node %s: Latencies: %v", proxy.nodeId, proxy.infrastructure.NodeLatencies)
			//log.Println(proxy.infrastructure.printInfrastructure())
		}
	}
}

func (proxy *Proxy) getServiceData(serviceName string) *Service {
	service, exists := proxy.infrastructure.Services[serviceName]
	if !exists {
		var err error
		service, err = proxy.k8sClient.GetService(serviceName)
		if err != nil {
			log.Printf("Error getting service data %s: %s", serviceName, err.Error())
			return nil
		}

		proxy.infrastructure.Services[serviceName] = service

		go proxy.subscribeToServiceInstanceChanges(serviceName)

		log.Println(proxy.infrastructure.printServices())
	}

	return service
}

func (proxy *Proxy) measureLatencies() {
	latencies := make(map[string]int64)
	for _, node := range proxy.infrastructure.Nodes {
		if node.Id != proxy.nodeId {
			var serverUrl string
			if proxy.simulation {
				serverUrl = fmt.Sprintf("http://qedgeproxy-%s-service:%d/%s", node.Id, proxy.proxyServerPort, pingURLSuffix)
			} else {
				serverUrl = fmt.Sprintf("http://%s:%d/%s", node.ProxyIp, proxy.proxyServerPort, pingURLSuffix)
			}
			pingTime := pingHost(serverUrl, 3)
			latencies[node.Id] = pingTime
		}
	}

	proxy.infrastructure.NodeLatencies = latencies
}

func (proxy *Proxy) subscribeToServiceInstanceChanges(serviceName string) {
	var wg sync.WaitGroup
	wg.Add(1)

	topic := fmt.Sprintf(instanceChangeTopic, serviceName)
	if token := proxy.pmc.mqttClient.Subscribe(topic, 0, proxy.handleInstanceChange); token.Wait() && token.Error() != nil {
		log.Fatalf("Error subscribing to topic: %v", token.Error())
	}

	wg.Wait()
}

func (proxy *Proxy) handleInstanceChange(client mqtt.Client, msg mqtt.Message) {
	nodeId, serviceName, instanceId, err := extractInstanceDataFromTopic(msg.Topic())
	if err != nil {
		log.Println("Error extracting service name and instance ID from topic: ", err.Error())
		return
	}

	message := &Message{}
	json.Unmarshal([]byte(string(msg.Payload())), message)

	if message.Type == InstanceAdded_MessageType || message.Type == InstanceRunning_MessageType {
		instanceMessage := &InstanceMessage{}
		mapstructure.Decode(message.MessageData, instanceMessage)

		if instanceMessage.IpAddress == "" {
			log.Println("No IP for new instance. Skipping...")
			return
		}

		instance := &ServiceInstance{
			Id:         instanceId,
			IpAddress:  instanceMessage.IpAddress,
			Port:       int64(instanceMessage.Port),
			HostNodeId: nodeId,
		}

		instances := proxy.infrastructure.Services[serviceName].Instances
		proxy.infrastructure.Services[serviceName].Instances = append(instances, instance)

		proxy.implementation.handleInstanceAdded(serviceName, instance)
	} else if message.Type == InstanceRemoved_MessageType || message.Type == InstanceStopped_MessageType {
		instances := proxy.infrastructure.Services[serviceName].Instances
		for i, instance := range instances {
			if instance.Id == instanceId {
				// Remove the instance from the slice
				proxy.infrastructure.Services[serviceName].Instances = append(instances[:i], instances[i+1:]...)
				break
			}
		}

		proxy.implementation.handleInstanceRemoved(serviceName, instanceId)
	}
}

func (proxy *Proxy) logLatencyToCSV(timestamp time.Time, instanceId string, nodeId string, latency int, processingLatency int,
	statusCode int) {
	proxy.fileMutex.Lock()
	defer proxy.fileMutex.Unlock()

	// Open file in append mode (or create if it doesn't exist)
	file, err := os.OpenFile("latency_log.csv", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		log.Printf("Error opening CSV file: %v", err)
		return
	}
	defer file.Close()

	// Create CSV writer
	writer := csv.NewWriter(file)
	defer writer.Flush()

	// Write record to CSV
	record := []string{timestamp.Format(time.RFC3339), instanceId, nodeId, fmt.Sprintf("%d", latency), fmt.Sprintf("%d", processingLatency),
		fmt.Sprintf("%d", statusCode)}
	if err := writer.Write(record); err != nil {
		log.Printf("Error writing to CSV file: %v", err)
	}
}
