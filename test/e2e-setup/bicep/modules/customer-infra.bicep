@description('If set to true, the cluster will not be deleted automatically after few days.')
param persistTagValue bool = false

@description('Network Security Group Name')
param customerNsgName string = 'customer-nsg'

@description('Virtual Network Name')
param customerVnetName string = 'customer-vnet'

@description('Subnet Name')
param customerVnetSubnetName string = 'customer-subnet-1'

@description('The name of the encryption key for etcd')
param customerEtcdEncryptionKeyName string = 'etcd-data-kms-encryption-key'

@description('Cluster name used to ensure unique resource names within the resource group')
param clusterName string = ''

@description('If set to true, creates a private KeyVault with publicNetworkAccess disabled')
param privateKeyVault bool = false

@description('Assign Key Vault Crypto Officer role to the deployer on the customer KeyVault that contains etcd encryption key')
param assignKeyVaultCryptoOfficer bool = false

@description('Enable soft delete on the customer Key Vault')
param enableKeyVaultSoftDelete bool = false

@description('Enable purge protection on the customer Key Vault (requires soft delete)')
param enableKeyVaultPurgeProtection bool = false

@description('Soft delete retention in days')
param keyVaultSoftDeleteRetentionInDays int = 7

@description('If set to true, attaches a NAT Gateway to the primary subnet and disables its default outbound access, for UserDefinedRouting testing')
param attachNatGateway bool = false

@description('If set to true, disables default outbound access on the primary subnet without attaching any egress mechanism (no NAT Gateway, no route table), for UserDefinedRouting zero-egress testing. Ignored if attachNatGateway is true.')
param zeroEgress bool = false

@description('If set to true, attaches a route table to the primary subnet sending 0.0.0.0/0 to a NAT-ing virtual appliance VM in a dedicated subnet, and disables the primary subnet default outbound access. This is the only mode that exercises an actual user-defined route. Ignored if attachNatGateway is true.')
param attachUdrAppliance bool = false

@description('SSH public key for the UDR virtual appliance VM. Required when attachUdrAppliance is true.')
@secure()
param udrApplianceSshPublicKey string = ''

@description('VM size for the UDR virtual appliance.')
param udrApplianceVmSize string = 'Standard_D2s_v3'

@description('Admin username for the UDR virtual appliance VM.')
param udrApplianceAdminUsername string = 'azureuser'

//
// Variables
//

var randomSuffix = toLower(uniqueString(resourceGroup().id, clusterName))

// The Key Vault Name is defined here in a variable instead of using a
// parameter because of strict Azure requirements for KeyVault names
// (KeyVault names are globally unique and must be between 3-24 alphanumeric
// characters).
var customerKeyVaultName = 'cust-kv-${randomSuffix}'

//
// Network
//

var addressPrefix = '10.0.0.0/16'
var subnetPrefix = '10.0.0.0/24'
var vnetIntegrationSubnetPrefix = '10.0.1.0/24'

// UDR virtual appliance lives in its own subnet so that the route table applied
// to the primary subnet does not also apply to the appliance itself, which would
// black-hole the appliance's own egress through itself.
var udrApplianceSubnetName = 'customer-udr-appliance-subnet'
var udrApplianceSubnetPrefix = '10.0.2.0/24'

// Statically assigned so the route table can name the next hop without depending
// on the appliance NIC. Taking the NIC's allocated address instead would be
// circular: NIC -> subnet -> route table -> NIC. Azure reserves .0-.3 in every
// subnet, so .4 is the first assignable address.
var udrApplianceNextHopIPAddress = '10.0.2.4'

resource customerNsg 'Microsoft.Network/networkSecurityGroups@2023-05-01' = {
  name: customerNsgName
  location: resourceGroup().location
  tags: {
    persist: string(persistTagValue)
  }
}

resource natGatewayPublicIP 'Microsoft.Network/publicIPAddresses@2023-05-01' = if (attachNatGateway) {
  name: '${customerVnetName}-natgw-pip'
  location: resourceGroup().location
  sku: {
    name: 'Standard'
  }
  properties: {
    publicIPAllocationMethod: 'Static'
    publicIPAddressVersion: 'IPv4'
  }
}

resource natGateway 'Microsoft.Network/natGateways@2023-05-01' = if (attachNatGateway) {
  name: '${customerVnetName}-natgw'
  location: resourceGroup().location
  sku: {
    name: 'Standard'
  }
  properties: {
    idleTimeoutInMinutes: 4
    publicIpAddresses: [
      {
        id: natGatewayPublicIP!.id
      }
    ]
  }
}

resource udrApplianceRouteTable 'Microsoft.Network/routeTables@2023-05-01' = if (attachUdrAppliance) {
  name: '${customerVnetName}-udr-rt'
  location: resourceGroup().location
  properties: {
    disableBgpRoutePropagation: false
    routes: [
      {
        name: 'default-via-appliance'
        properties: {
          addressPrefix: '0.0.0.0/0'
          nextHopType: 'VirtualAppliance'
          nextHopIpAddress: udrApplianceNextHopIPAddress
        }
      }
    ]
  }
}

resource customerVnet 'Microsoft.Network/virtualNetworks@2023-05-01' = {
  name: customerVnetName
  location: resourceGroup().location
  tags: {
    persist: string(persistTagValue)
  }
  properties: {
    addressSpace: {
      addressPrefixes: [
        addressPrefix
      ]
    }
    subnets: concat(
      [
        {
          name: customerVnetSubnetName
          properties: union(
            {
              addressPrefix: subnetPrefix
              networkSecurityGroup: {
                id: customerNsg.id
              }
            },
            attachNatGateway
              ? {
                  natGateway: {
                    id: natGateway!.id
                  }
                  defaultOutboundAccess: false
                }
              : (attachUdrAppliance
                  ? {
                      routeTable: {
                        id: udrApplianceRouteTable!.id
                      }
                      defaultOutboundAccess: false
                    }
                  : (zeroEgress
                      ? {
                          defaultOutboundAccess: false
                        }
                      : {}))
          )
        }
        {
          name: 'customer-vnet-integration-subnet'
          properties: {
            addressPrefix: vnetIntegrationSubnetPrefix
            delegations: [
              {
                name: 'aro-hcp-delegation'
                properties: {
                  serviceName: 'Microsoft.RedHatOpenShift/hcpOpenShiftClusters'
                }
              }
            ]
          }
        }
      ],
      // Deliberately conditional rather than always present: every other test
      // deploys this same module, and adding a subnet unconditionally would
      // change their VNet shape for no reason.
      attachUdrAppliance
        ? [
            {
              name: udrApplianceSubnetName
              properties: {
                addressPrefix: udrApplianceSubnetPrefix
              }
            }
          ]
        : []
    )
  }
}

//
// UDR virtual appliance
//
// A minimal NAT-ing appliance: IP forwarding plus an iptables MASQUERADE rule
// for the primary subnet. It exists so the primary subnet can have a real
// user-defined route to a real next hop, which is the thing under test. It is
// not a model of any production egress design.
//

resource udrAppliancePublicIP 'Microsoft.Network/publicIPAddresses@2023-05-01' = if (attachUdrAppliance) {
  name: '${customerVnetName}-udr-appliance-pip'
  location: resourceGroup().location
  sku: {
    name: 'Standard'
  }
  properties: {
    publicIPAllocationMethod: 'Static'
    publicIPAddressVersion: 'IPv4'
  }
}

resource udrApplianceNic 'Microsoft.Network/networkInterfaces@2023-05-01' = if (attachUdrAppliance) {
  name: '${customerVnetName}-udr-appliance-nic'
  location: resourceGroup().location
  properties: {
    // Without this, Azure drops any packet whose destination IP is not the
    // NIC's own address, so the appliance could never forward.
    enableIPForwarding: true
    ipConfigurations: [
      {
        name: 'ipconfig1'
        properties: {
          subnet: {
            id: '${customerVnet.id}/subnets/${udrApplianceSubnetName}'
          }
          privateIPAllocationMethod: 'Static'
          privateIPAddress: udrApplianceNextHopIPAddress
          publicIPAddress: {
            id: udrAppliancePublicIP!.id
          }
        }
      }
    ]
  }
}

resource udrApplianceVm 'Microsoft.Compute/virtualMachines@2023-03-01' = if (attachUdrAppliance) {
  name: '${customerVnetName}-udr-appliance'
  location: resourceGroup().location
  properties: {
    hardwareProfile: {
      vmSize: udrApplianceVmSize
    }
    osProfile: {
      computerName: 'udr-appliance'
      adminUsername: udrApplianceAdminUsername
      linuxConfiguration: {
        disablePasswordAuthentication: true
        ssh: {
          publicKeys: [
            {
              path: '/home/${udrApplianceAdminUsername}/.ssh/authorized_keys'
              keyData: udrApplianceSshPublicKey
            }
          ]
        }
      }
    }
    storageProfile: {
      imageReference: {
        publisher: 'Canonical'
        offer: '0001-com-ubuntu-server-jammy'
        sku: '22_04-lts-gen2'
        version: 'latest'
      }
      osDisk: {
        createOption: 'FromImage'
        managedDisk: {
          storageAccountType: 'Premium_LRS'
        }
      }
    }
    networkProfile: {
      networkInterfaces: [
        {
          id: udrApplianceNic!.id
        }
      ]
    }
  }
}

resource udrApplianceConfigure 'Microsoft.Compute/virtualMachines/extensions@2023-03-01' = if (attachUdrAppliance) {
  parent: udrApplianceVm
  name: 'configureNat'
  location: resourceGroup().location
  properties: {
    publisher: 'Microsoft.Azure.Extensions'
    type: 'CustomScript'
    typeHandlerVersion: '2.1'
    autoUpgradeMinorVersion: true
    settings: {}
    protectedSettings: {
      // NAT first and joined with &&, so a failure here fails the extension and
      // the test reports a broken appliance rather than a broken feature. The
      // egress-logging setup that follows is deliberately separated by ';' and
      // suffixed '|| true': it is diagnostic only, and must never be able to
      // break the egress path it exists to observe.
      //
      // journald rate limiting is disabled before the LOG rule is installed.
      // Left at its default it silently discards kernel messages under load,
      // which would quietly under-report the destination set — the one thing
      // this capture must not do.
      commandToExecute: 'sysctl -w net.ipv4.ip_forward=1 && echo net.ipv4.ip_forward=1 > /etc/sysctl.d/99-udr-appliance.conf && iptables -t nat -A POSTROUTING -s ${subnetPrefix} -o eth0 -j MASQUERADE && iptables -A FORWARD -s ${subnetPrefix} -j ACCEPT && iptables -A FORWARD -d ${subnetPrefix} -j ACCEPT; mkdir -p /etc/systemd/journald.conf.d && printf \'[Journal]\\nRateLimitIntervalSec=0\\nRateLimitBurst=0\\n\' > /etc/systemd/journald.conf.d/99-udr-egress.conf && systemctl restart systemd-journald || true; iptables -I FORWARD 1 -s ${subnetPrefix} -m conntrack --ctstate NEW -j LOG --log-prefix "UDR-EGRESS " --log-level 6 || true'
    }
  }
}

//
// KeyVault
//

resource customerKeyVault 'Microsoft.KeyVault/vaults@2026-02-01' = {
  name: customerKeyVaultName
  location: resourceGroup().location
  properties: {
    enableRbacAuthorization: true
    enableSoftDelete: enableKeyVaultSoftDelete ? true : null
    enablePurgeProtection: enableKeyVaultPurgeProtection ? true : null
    softDeleteRetentionInDays: enableKeyVaultSoftDelete ? keyVaultSoftDeleteRetentionInDays : null
    tenantId: subscription().tenantId
    publicNetworkAccess: privateKeyVault ? 'Disabled' : 'Enabled'
    sku: {
      family: 'A'
      name: 'standard'
    }
  }
}

resource etcdEncryptionKey 'Microsoft.KeyVault/vaults/keys@2026-02-01' = {
  parent: customerKeyVault
  name: customerEtcdEncryptionKeyName
  properties: {
    kty: 'RSA'
    keySize: 2048
  }
}

// Key Vault Crypto Officer: allows key management operations (create, rotate, disable).
// Assigned to the test runner principal so E2E tests can rotate etcd encryption keys.
// https://learn.microsoft.com/en-us/azure/role-based-access-control/built-in-roles/security#key-vault-crypto-officer
var keyVaultCryptoOfficerRoleId = subscriptionResourceId(
  'Microsoft.Authorization/roleDefinitions',
  '14b46e9e-c2b7-41b4-b07b-48a6ebf60603'
)

resource customerKeyVaultCryptoOfficerRoleAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = if (assignKeyVaultCryptoOfficer) {
  name: guid(resourceGroup().id, deployer().objectId, keyVaultCryptoOfficerRoleId, customerKeyVault.id)
  scope: customerKeyVault
  properties: {
    principalId: deployer().objectId
    principalType: contains(deployer(), 'userPrincipalName') && !empty(deployer().userPrincipalName) ? 'User' : 'ServicePrincipal'
    roleDefinitionId: keyVaultCryptoOfficerRoleId
  }
}

resource privateEndpointDnsZone 'Microsoft.Network/privateDnsZones@2020-06-01' = if (privateKeyVault) {
  name: 'privatelink.vaultcore.azure.net'
  location: 'global'
  properties: {}
  dependsOn: [
    privateEndpoint
  ]
}

resource privateEndpoint 'Microsoft.Network/privateEndpoints@2023-09-01' = if (privateKeyVault) {
  name: 'kv-private-endpoint'
  properties: {
    privateLinkServiceConnections: [
      {
        name: 'kv-private-endpoint'
        properties: {
          privateLinkServiceId: customerKeyVault.id
          groupIds: ['vault']
        }
      }
    ]
    subnet: {
      id: customerVnet.properties.subnets[0].id
    }
  }
  location: resourceGroup().location
}

resource privateEndpointDnsGroup 'Microsoft.Network/privateEndpoints/privateDnsZoneGroups@2023-09-01' = if (privateKeyVault) {
  name: 'kv-private-ep-dns-group'
  parent: privateEndpoint
  properties: {
    privateDnsZoneConfigs: [
      {
        name: 'config1'
        properties: {
          privateDnsZoneId: privateEndpointDnsZone.id
        }
      }
    ]
  }
  dependsOn: [
    privateDnsZoneVnetLink
  ]
}

resource privateDnsZoneVnetLink 'Microsoft.Network/privateDnsZones/virtualNetworkLinks@2020-06-01' = if (privateKeyVault) {
  name: uniqueString('kv-private-dns-zone-link')
  parent: privateEndpointDnsZone
  location: 'global'
  properties: {
    registrationEnabled: false
    virtualNetwork: {
      id: customerVnet.id
    }
  }
}

//
// outputs
//

@description('Network Security Group Name')
output nsgName string = customerNsgName

@description('Virtual Network Name')
output vnetName string = customerVnetName

@description('Subnet Name')
output vnetSubnetName string = customerVnetSubnetName

@description('Key Vault Name')
output keyVaultName string = customerKeyVaultName

@description('The name of the encryption key for etcd')
output etcdEncryptionKeyName string = customerEtcdEncryptionKeyName

@description('Network Security Group Resource ID')
output nsgID string = customerNsg.id

@description('Customer VNet Subnet Resource ID')
output vnetSubnetID string = '${customerVnet.id}/subnets/${customerVnetSubnetName}'

@description('Customer VNet Integration Subnet Resource ID')
output vnetIntegrationSubnetID string = '${customerVnet.id}/subnets/customer-vnet-integration-subnet'

@description('The version of the etcd encryption key')
output etcdEncryptionKeyVersion string = last(split(etcdEncryptionKey.properties.keyUriWithVersion, '/'))

@description('NAT Gateway public IP address, used to verify UDR egress traffic')
output natGatewayPublicIP string = attachNatGateway ? natGatewayPublicIP!.properties.ipAddress : ''

@description('UDR virtual appliance public IP address, used to verify that egress leaves via the user-defined route')
output udrAppliancePublicIP string = attachUdrAppliance ? udrAppliancePublicIP!.properties.ipAddress : ''

@description('UDR virtual appliance private IP address, i.e. the next hop of the user-defined route')
output udrApplianceNextHopIP string = attachUdrAppliance ? udrApplianceNextHopIPAddress : ''

@description('UDR virtual appliance VM name, used to harvest the egress destination log from the appliance')
output udrApplianceVmName string = attachUdrAppliance ? '${customerVnetName}-udr-appliance' : ''
