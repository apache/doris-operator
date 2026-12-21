// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package mysql

import (
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

const (
	COMPUTE_GROUP_ID = "compute_group_id"
)

type DBConfig struct {
	User     string
	Password string
	Host     string
	Port     string
	Database string
	// Timeout bounds connection establishment and each network read/write when set.
	Timeout time.Duration
}

type TLSConfig struct {
	CAFileName         string
	ClientCertFileName string
	ClientKeyFileName  string
}

func NewDBConfig() DBConfig {
	return DBConfig{
		Database: "mysql",
	}
}

type DB struct {
	*sqlx.DB
}

// Debugging this code cannot be done through a standalone process on the host machine;
// it can only be done by building the operator because it depends on the network configuration of the Kubernetes cluster.

func NewDorisSqlDB(cfg DBConfig, tlsConfig *TLSConfig, secret *corev1.Secret) (*DB, error) {
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%s)/%s", cfg.User, cfg.Password, cfg.Host, cfg.Port, cfg.Database)
	params := url.Values{}
	if cfg.Timeout > 0 {
		for _, key := range []string{"timeout", "readTimeout", "writeTimeout"} {
			params.Set(key, cfg.Timeout.String())
		}
	}
	rootCertPool := x509.NewCertPool()

	if tlsConfig != nil && secret != nil {
		ca := secret.Data[tlsConfig.CAFileName]
		clientCert := secret.Data[tlsConfig.ClientCertFileName]
		clientKey := secret.Data[tlsConfig.ClientKeyFileName]
		if ok := rootCertPool.AppendCertsFromPEM(ca); !ok {
			klog.Errorf("NewDorisSqlDB append cert from pem failed")
			return nil, errors.New("NewDorisSqlDB append cert from pem failed")
		}
		clientCerts := make([]tls.Certificate, 0, 1)
		cCert, err := tls.X509KeyPair(clientCert, clientKey)
		if err != nil {
			return nil, errors.New("NewDorisSqlDB load x509 key pair failed," + err.Error())
		}

		clientCerts = append(clientCerts, cCert)
		registerKey := secret.Namespace + "-" + secret.Name
		if err = mysql.RegisterTLSConfig(registerKey, &tls.Config{
			RootCAs:      rootCertPool,
			Certificates: clientCerts,
		}); err != nil {
			return nil, errors.New("NewDorisSqlDB register tls config failed," + err.Error())
		}
		params.Set("tls", registerKey)
	}

	if len(params) > 0 {
		dsn += "?" + params.Encode()
	}
	db, err := sqlx.Open("mysql", dsn)
	if err != nil {
		klog.Errorf("NewDorisSqlDB sqlx.Open failed open doris sql client connection, err: %s \n", err.Error())
		return nil, err
	}

	if err = db.Ping(); err != nil {
		db.Close()
		return nil, managementLoginError(err)
	}
	return &DB{db}, nil
}

// A server's access-denied message can include the login name and source host.
// Classify only the handshake failure, not privilege errors from subsequent SQL.
func managementLoginError(err error) error {
	var denied *mysql.MySQLError
	if errors.As(err, &denied) && denied.Number == 1045 {
		return condition.Block(condition.ReasonManagementLoginFailed, errors.New("FE rejected the management login (MySQL 1045). Check the configured account and password against the running database"))
	}
	return err
}

func NewDorisMasterSqlDB(dbConf DBConfig, tlsConfig *TLSConfig, secret *corev1.Secret) (*DB, error) {
	loadBalanceDBClient, err := NewDorisSqlDB(dbConf, tlsConfig, secret)
	if err != nil {
		klog.Errorf("NewDorisMasterSqlDB failed, get fe node connection err:%s", err.Error())
		return nil, err
	}
	master, _, err := loadBalanceDBClient.GetFollowers()
	if err != nil {
		loadBalanceDBClient.Close()
		klog.Errorf("NewDorisMasterSqlDB GetFollowers master failed, err:%s", err.Error())
		return nil, err
	}
	var masterDBClient *DB
	if master.CurrentConnected == "Yes" {
		masterDBClient = loadBalanceDBClient
	} else {
		// loadBalanceDBClient should be closed
		defer loadBalanceDBClient.Close()
		// Get the connection to the master
		masterDBClient, err = NewDorisSqlDB(DBConfig{
			User:     dbConf.User,
			Password: dbConf.Password,
			Host:     master.Host,
			Port:     dbConf.Port,
			Database: "mysql",
			Timeout:  dbConf.Timeout,
		}, tlsConfig, secret)
		if err != nil {
			klog.Errorf("NewDorisMasterSqlDB failed, get fe master connection  err:%s", err.Error())
			return nil, err
		}
	}
	return masterDBClient, nil
}

func (db *DB) Close() error {
	return db.DB.Close()
}

func (db *DB) Exec(query string, args ...interface{}) (sql.Result, error) {
	return db.DB.Unsafe().Exec(query, args...)
}

func (db *DB) Select(dest interface{}, query string, args ...interface{}) error {
	return db.DB.Select(dest, query, args...)
}

func (db *DB) USelect(dest interface{}, query string, args ...interface{}) error {
	return db.DB.Unsafe().Select(dest, query, args...)
}

func (db *DB) ShowFrontends() ([]*Frontend, error) {
	var fes []*Frontend
	err := db.USelect(&fes, "show frontends")
	return fes, err
}

func (db *DB) ShowBackends() ([]*Backend, error) {
	var bes []*Backend
	err := db.USelect(&bes, "show backends")
	return bes, err
}

// ShowScaleBackends rejects unsupported FE schemas. In particular, a missing
// TabletNum column must never be decoded as proof that a CN holds no tablets.
func (db *DB) ShowScaleBackends() ([]*Backend, error) {
	rows, err := db.DB.Unsafe().Queryx("SHOW BACKENDS")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"BackendId", "Host", "HeartbeatPort", "LastHeartbeat", "Alive", "SystemDecommissioned", "TabletNum", "Status", "NodeRole"} {
		if !slices.Contains(columns, key) {
			return nil, fmt.Errorf("SHOW BACKENDS is missing %s", key)
		}
	}
	var backends []*Backend
	for rows.Next() {
		var be Backend
		if err := rows.StructScan(&be); err != nil {
			return nil, err
		}
		backends = append(backends, &be)
	}
	return backends, rows.Err()
}

func (db *DB) DecommissionBE(nodes []*Backend) error {
	if len(nodes) == 0 {
		klog.Infoln("mysql DecommissionBE BE node is empty")
		return nil
	}
	nodesString := fmt.Sprintf(`"%s:%d"`, nodes[0].Host, nodes[0].HeartbeatPort)
	for _, node := range nodes[1:] {
		nodesString = nodesString + fmt.Sprintf(`,"%s:%d"`, node.Host, node.HeartbeatPort)
	}

	alter := fmt.Sprintf("ALTER SYSTEM DECOMMISSION BACKEND %s;", nodesString)
	_, err := db.Exec(alter)
	return err
}

func (db *DB) DropBE(nodes []*Backend) error {
	if len(nodes) == 0 {
		klog.Infoln("mysql DropBE BE node is empty")
		return nil
	}

	for _, node := range nodes {
		alter := fmt.Sprintf(`ALTER SYSTEM DROPP BACKEND "%s:%d";`, node.Host, node.HeartbeatPort)
		if _, err := db.Exec(alter); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) DropObserver(nodes []*Frontend) error {
	if len(nodes) == 0 {
		klog.Infoln("DropObserver observer node is empty")
		return nil
	}
	for _, node := range nodes {
		alter := fmt.Sprintf(`ALTER SYSTEM DROP OBSERVER "%s:%d";`, node.Host, node.EditLogPort)
		if _, err := db.Exec(alter); err != nil {
			return fmt.Errorf("drop observer %s:%d failed: %w", node.Host, node.EditLogPort, err)
		}
	}
	return nil
}

func (db *DB) GetObservers() ([]*Frontend, error) {
	frontends, err := db.ShowFrontends()
	if err != nil {
		klog.Errorf("GetObservers show frontends failed, err: %s\n", err.Error())
		return nil, err
	}
	var res []*Frontend
	for _, fe := range frontends {
		if fe.Role == FE_OBSERVE_ROLE {
			res = append(res, fe)
		}
	}
	return res, nil
}

func (db *DB) GetBackendsByComputeGroupId(cgid string) ([]*Backend, error) {
	backends, err := db.ShowBackends()
	if err != nil {
		klog.Errorf("GetBackendsByComputeGroupId show backends failed, err: %s\n", err.Error())
		return nil, err
	}
	var res []*Backend
	for _, be := range backends {
		var m map[string]interface{}
		err := json.Unmarshal([]byte(be.Tag), &m)
		if err != nil {
			klog.Errorf("GetBackendsByComputeGroupId backends tag stirng to map failed, tag: %s, err: %s\n", be.Tag, err.Error())
			return nil, err
		}
		if _, ok := m[COMPUTE_GROUP_ID]; !ok {
			errMsg := fmt.Sprintf("GetBackendsByComputeGroupId backends tag get compute_group_name failed, tag: %s, err: no compute_group_id field found", be.Tag)
			klog.Errorf(errMsg)
			return nil, errors.New(errMsg)
		}

		computegroupId := fmt.Sprintf("%s", m[COMPUTE_GROUP_ID])
		if computegroupId == cgid {
			res = append(res, be)
		}
	}
	return res, nil
}

// GetFollowers return fe master,all followers(including master) and err
func (db *DB) GetFollowers() (*Frontend, []*Frontend, error) {
	frontends, err := db.ShowFrontends()
	if err != nil {
		klog.Errorf("GetFollowers show frontends failed, err: %s\n", err.Error())
		return nil, nil, err
	}
	var res []*Frontend
	var master *Frontend
	for _, fe := range frontends {
		if fe.Role == FE_FOLLOWER_ROLE {
			res = append(res, fe)
		}
		if fe.IsMaster {
			if master != nil || fe.Role != FE_FOLLOWER_ROLE {
				return nil, nil, errors.New("SHOW FRONTENDS returned ambiguous master membership")
			}
			master = fe
		}
	}
	if master == nil {
		return nil, nil, errors.New("SHOW FRONTENDS returned no master")
	}
	return master, res, nil
}
